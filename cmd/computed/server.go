package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/image"
	"github.com/Rashid2G/compute/internal/jobs"
	"github.com/Rashid2G/compute/internal/master/auth"
	"github.com/Rashid2G/compute/internal/master/ipam"
	"github.com/Rashid2G/compute/internal/master/pki"
	"github.com/Rashid2G/compute/internal/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	fcruntime "github.com/Rashid2G/compute/internal/runtime/firecracker"
	podmanruntime "github.com/Rashid2G/compute/internal/runtime/podman"
	qemuruntime "github.com/Rashid2G/compute/internal/runtime/qemu"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	storeDB "github.com/Rashid2G/compute/internal/store/db"
	storedb "github.com/Rashid2G/compute/internal/store/db"
	"github.com/Rashid2G/compute/internal/tailscale"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

type Server struct {
	store         *db.Store
	vmMgr         *vm.Manager
	sandboxSvc    *sandbox.Service
	ipamCtrl      *ipam.Controller
	cfg           config.GlobalConfig
	mux           *http.ServeMux
	workers       *scheduler.WorkerRegistry
	scheduler     *scheduler.Scheduler
	jobRunner     *jobs.Runner
	authMgr       *auth.Manager
	metaStore     *store.Store
	fcVersion     string
	ingressProxy  *network.IngressProxy
	dns           *dnsRuntime
	guiHandler    http.Handler
	servePorts    *servePortRegistry
	serveTokenKey []byte

	// DNS/ingress caches (daemon-owned, response only).
	userIndexMu     sync.RWMutex
	userIndex       map[string]*storedb.User
	userIndexExpiry time.Time
	vmListMu        sync.RWMutex
	vmListCache     map[string]vmListEntry
	dnsHostMu       sync.RWMutex
	dnsHostIPs      []net.IP
	dnsHostExpiry   time.Time

	tailnetDomainMu     sync.RWMutex
	tailnetDomain       string
	tailnetDomainExpiry time.Time

	tailscaleMu   sync.Mutex
	tailscaleOpMu sync.Mutex
	tailscaleMgr  *tailscale.Manager

	eventMu             sync.RWMutex
	eventSubs           map[chan *db.AuditEvent]struct{}
	wsMu                sync.RWMutex
	wsClients           map[*wsClient]struct{}
	portForwardMu       sync.Mutex
	resourceSampleMu    sync.Mutex
	resourceSamples     resourceSampleState
	adminResourcesMu    sync.Mutex
	adminResourcesCache *adminResourcesResponse
	adminResourcesAt    time.Time

	opQueueOnce       sync.Once
	opQueue           *serverOpQueue
	createPlaceMu     sync.Mutex
	inFlightNodeVCPUs map[string]int
	inFlightNodeMemMB map[string]int
	inFlightNodeDisk  map[string]int
	taskMu            sync.Mutex
	tasks             map[string]*taskRecord
	taskOrder         []string
	feedbackTrackers  sync.Map // vmID -> *vmFeedbackTracker
	migratingVMs      sync.Map // vmKey -> *vmMigrationState
	reconcilerOnce    sync.Once
	reconciler        *workerReconciler

	rateLimiter          *RateLimiter
	webhookStatsMu       sync.Mutex
	allowPrivateWebhooks bool
	setupMgr             *SetupManager
}

type vmFeedbackTracker struct {
	mu          sync.Mutex
	subscribers map[chan []byte]struct{}
	buffer      []byte
	done        chan struct{}
}

func (t *vmFeedbackTracker) emit(data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buffer = append(t.buffer, data...)
	for ch := range t.subscribers {
		select {
		case ch <- data:
		default:
		}
	}
}

func (t *vmFeedbackTracker) finish() {
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case <-t.done:
	default:
		close(t.done)
	}
}

func (s *Server) getOrCreateFeedbackTracker(vmID string) *vmFeedbackTracker {
	val, ok := s.feedbackTrackers.Load(vmID)
	if ok {
		return val.(*vmFeedbackTracker)
	}
	t := &vmFeedbackTracker{
		subscribers: make(map[chan []byte]struct{}),
		done:        make(chan struct{}),
	}
	actual, _ := s.feedbackTrackers.LoadOrStore(vmID, t)
	return actual.(*vmFeedbackTracker)
}

// detectFirecrackerVersion returns the installed Firecracker version (e.g. "v1.17.0").
func detectFirecrackerVersion(bin string) string {
	if bin == "" {
		bin = "/usr/local/bin/firecracker"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return ""
	}
	for _, field := range strings.Fields(string(out)) {
		if len(field) > 1 && field[0] == 'v' && field[1] >= '0' && field[1] <= '9' {
			return field
		}
	}
	return ""
}

// NewMasterServer creates a control-plane-only Server backed solely by store and enrolled workers.
func NewMasterServer(store *db.Store, cfg config.GlobalConfig) *Server {
	cfg.Server.Mode = config.ModeMaster
	return NewServerWithDeps(store, nil, cfg)
}

// NewServer creates an all-in-one Server backed by a local VM manager (and optional nil store).
func NewServer(vmMgr *vm.Manager, cfg config.GlobalConfig) *Server {
	var st *db.Store
	if vmMgr != nil {
		st = vmMgr.GetStore()
	}
	return NewServerWithDeps(st, vmMgr, cfg)
}

func NewServerWithDeps(st *db.Store, vmMgr *vm.Manager, cfg config.GlobalConfig) *Server {
	if st == nil && vmMgr != nil {
		st = vmMgr.GetStore()
	}
	localRuntime := vmMgr != nil && !cfg.IsMasterOnly()
	if localRuntime && vmMgr.GetImageBuilder() != nil {
		if vmMgr.GetImageBuilder().GetVMRunner() == nil {
			vmMgr.GetImageBuilder().SetVMRunner(vmMgr.AsImageVMRunner())
		}
	}
	workers := scheduler.NewWorkerRegistry()
	var fcVersion string
	if localRuntime {
		fcVersion = detectFirecrackerVersion(cfg.Server.FirecrackerBin)
	}
	var sched *scheduler.Scheduler
	var jobRunner *jobs.Runner
	if st != nil {
		sched = scheduler.NewScheduler(workers, st)
		if localRuntime && cfg.Jobs.LocalExecution {
			jobRunner = jobs.NewRunner(vmMgr, cfg.Jobs.MaxConcurrent, time.Duration(cfg.Jobs.BootTimeoutSeconds)*time.Second)
			sched.SetLocalExecutor(jobRunner)
			if n, err := st.FailStaleJobs(context.Background()); err == nil && n > 0 {
				log.Printf("[computed] marked %d interrupted job(s) as failed", n)
			}
		} else if n, err := st.FailStaleJobs(context.Background()); err == nil && n > 0 {
			log.Printf("[computed] marked %d interrupted job(s) as failed", n)
		}
		sched.Start(context.Background())

		initCtx := context.Background()

		// 1. Ensure a single canonical "default" WorkerPool exists in SQLite
		// (consolidating legacy migration seed "pool_default" -> "default").
		if err := st.EnsureDefaultWorkerPool(initCtx); err != nil {
			log.Printf("[computed] warning: failed to ensure default worker pool: %v", err)
		}

		// 2. Register/update local host node in worker_nodes only when running a local Firecracker runtime.
		now := time.Now().UTC()
		hostname, err := os.Hostname()
		if err != nil || hostname == "" {
			hostname = "localhost"
		}
		if localRuntime {
			status := "ready"
			var existingLocal *db.WorkerNode
			if existing, err := st.GetWorkerNode(initCtx, "nod_host_local"); err == nil && existing != nil {
				existingLocal = existing
				if existing.Status == "cordoned" || existing.Status == "draining" {
					status = existing.Status
				}
			}
			underlayIP := "10.200.0.1"
			if cfg.Network.BridgeIP != "" {
				underlayIP = strings.Split(cfg.Network.BridgeIP, "/")[0]
			}
			physVCPUs, physMemMB, physDiskMB := getHostResources(0, 0, 0)
			hostVCPUs, hostMemMB, hostDiskMB := getHostResources(cfg.Resources.MaxTotalVCPUs, cfg.Resources.MaxTotalMemoryMB, int(cfg.Resources.MaxTotalDiskMB))
			allocVCPUs, allocMemMB, allocDiskMB := int(cfg.Resources.MaxTotalVCPUs), int(cfg.Resources.MaxTotalMemoryMB), int(cfg.Resources.MaxTotalDiskMB)
			if existingLocal != nil {
				if allocVCPUs == 0 && existingLocal.AllocatedVCPUs > 0 {
					allocVCPUs = existingLocal.AllocatedVCPUs
				}
				if allocMemMB == 0 && existingLocal.AllocatedMemMB > 0 {
					allocMemMB = existingLocal.AllocatedMemMB
				}
				if allocDiskMB == 0 && existingLocal.AllocatedDiskMB > 0 {
					allocDiskMB = existingLocal.AllocatedDiskMB
				}
			}
			localRuntimes := worker.DetectRuntimes(cfg.Server.FirecrackerBin, cfg.Server.JailerEnabled)
			if testing.Testing() {
				if fc, ok := localRuntimes["firecracker"]; ok && !fc.Available {
					fc.Available = true
					fc.ReasonUnavailable = ""
					localRuntimes["firecracker"] = fc
				}
			}
			localCapsJSON := `{"firecracker":true,"snapshots":true,"ebpf":true}`
			if rawCaps, err := json.Marshal(map[string]interface{}{
				"protocol_version": worker.ProtocolVersion,
				"features":         worker.DefaultWorkerFeatures,
				"runtimes":         localRuntimes,
				"firecracker":      localRuntimes["firecracker"].Available,
				"snapshots":        true,
				"ebpf":             true,
			}); err == nil {
				localCapsJSON = string(rawCaps)
			}
			localRuntimesJSON := "{}"
			if b, err := json.Marshal(localRuntimes); err == nil {
				localRuntimesJSON = string(b)
			}
			localFeaturesJSON := "[]"
			if b, err := json.Marshal(worker.DefaultWorkerFeatures); err == nil {
				localFeaturesJSON = string(b)
			}
			localNode := &db.WorkerNode{
				ID:               "nod_host_local",
				Name:             hostname,
				PoolID:           "default",
				Role:             "control-plane+worker",
				Status:           status,
				UnderlayIP:       underlayIP,
				Arch:             runtime.GOARCH,
				TotalVCPUs:       hostVCPUs,
				TotalMemMB:       hostMemMB,
				TotalDiskMB:      hostDiskMB,
				AllocatedVCPUs:   allocVCPUs,
				AllocatedMemMB:   allocMemMB,
				AllocatedDiskMB:  allocDiskMB,
				PhysicalVCPUs:    physVCPUs,
				PhysicalMemMB:    physMemMB,
				PhysicalDiskMB:   physDiskMB,
				LabelsJSON:       `{"kvm":"true","nvme":"true","role":"primary"}`,
				CapabilitiesJSON: localCapsJSON,
				RuntimesJSON:     localRuntimesJSON,
				ProtocolVersion:  worker.ProtocolVersion,
				FeaturesJSON:     localFeaturesJSON,
				AgentVersion:     version.Version,
				FCVersion:        fcVersion,
				LastHeartbeat:    &now,
			}
			_ = st.SaveWorkerNode(initCtx, localNode)
		} else if existing, err := st.GetWorkerNode(initCtx, "nod_host_local"); err == nil && existing != nil && existing.Status != "offline" {
			existing.Status = "offline"
			_ = st.SaveWorkerNode(initCtx, existing)
		}

		// 3. Seed initial system.daemon.started audit event if audit_events is empty
		if evts, err := st.ListAuditEvents(initCtx, 1); err == nil && len(evts) == 0 {
			_ = st.SaveAuditEvent(initCtx, &db.AuditEvent{
				ID:         "evt_daemon_boot",
				Timestamp:  now,
				Event:      "system.daemon.started",
				Actor:      "system",
				Target:     hostname,
				Status:     "delivered",
				DurationMs: 12,
				Payload:    fmt.Sprintf(`{"version":"%s","mode":"%s","arch":"%s"}`, version.Version, cfg.EffectiveMode(), runtime.GOARCH),
			})
		}

		// 3b. Prune finished operation/task history past its retention window.
		retentionCutoff := time.Now().UTC().Add(-operationRetention)
		_, _ = st.PruneOperations(initCtx, retentionCutoff)
		_, _ = st.PruneTaskRecords(initCtx, retentionCutoff)

		// 3c. The in-memory execution queue does not survive a restart. Mark
		// anything that was queued/running as interrupted so its visible status
		// stays truthful instead of appearing pending forever.
		if n, err := st.FailInterruptedOperations(initCtx, "interrupted by daemon restart"); err == nil && n > 0 {
			log.Printf("[computed] marked %d interrupted operation(s) as failed", n)
		}
		_, _ = st.FailInterruptedTaskRecords(initCtx)

		// 4. Auto-seed "base" default environment profile if environments table is empty
		if envs, err := st.ListEnvironments(initCtx); err == nil && len(envs) == 0 {
			_ = st.SaveEnvironment(initCtx, &db.EnvironmentProfile{
				OwnerID:             "default",
				Name:                "base",
				IsDefault:           true,
				Version:             1,
				SecretsEnabled:      true,
				ComputeCredsEnabled: true,
				BoatCredsEnabled:    true,
				AgentCredsEnabled:   true,
				CredentialProfile:   "Owner's default",
				GitHubReposEnabled:  false,
				GitHubRepos:         []string{},
				Secrets:             "",
				UpdatedAt:           now,
			})
		}
	}

	var authMgr *auth.Manager
	var metaStore *store.Store

	if cfg.Server.AuthEnabled || cfg.Server.AuthDBPath != "" {
		var authStore *store.Store
		var masterDir string
		if cfg.Server.AuthDBPath != "" && cfg.Server.AuthDBPath != cfg.Server.DBPath {
			masterDir = filepath.Dir(cfg.Server.AuthDBPath)
			_ = os.MkdirAll(masterDir, 0700)
			authStore, _ = store.Open(cfg.Server.AuthDBPath)
		} else if st != nil && st.UnifiedStore() != nil {
			authStore = st.UnifiedStore()
			masterDir = filepath.Dir(cfg.Server.DBPath)
			if masterDir == "" || masterDir == "." {
				masterDir = "/var/lib/compute/master"
			}
		} else {
			masterDir = filepath.Dir(cfg.Server.DBPath)
			if masterDir == "" || masterDir == "." {
				masterDir = "/var/lib/compute/master"
			}
			authDB := filepath.Join(masterDir, "auth.db")
			_ = os.MkdirAll(masterDir, 0700)
			authStore, _ = store.Open(authDB)
		}

		if authStore != nil {
			var mk *pki.MasterKey
			var err error
			if st != nil && authStore == st.UnifiedStore() && st.MasterKey() != nil {
				mk = st.MasterKey()
			} else {
				masterKeyPath := filepath.Join(masterDir, "master.key")
				mk, err = pki.LoadOrCreateMasterKey(masterKeyPath)
			}
			if err == nil {
				metaStore = authStore
				queries := storeDB.New(authStore.Writer())
				adminSecret := cfg.Server.AdminSecret
				if adminSecret == "" {
					adminSecret = os.Getenv("COMPUTE_ADMIN_SECRET")
				}
				authMgr = auth.NewManager(queries, mk, 7*24*time.Hour, adminSecret)

				adminUsername := strings.TrimSpace(strings.ToLower(cfg.Server.AdminUsername))
				if adminUsername == "" {
					adminUsername = strings.TrimSpace(strings.ToLower(os.Getenv("COMPUTE_ADMIN_USERNAME")))
				}
				if adminUsername == "" {
					adminUsername = "admin"
				}
				adminEmail := strings.TrimSpace(cfg.Server.AdminEmail)
				if adminEmail == "" {
					adminEmail = strings.TrimSpace(os.Getenv("COMPUTE_ADMIN_EMAIL"))
				}
				if adminEmail == "" {
					adminEmail = "admin@compute.local"
				}
				authMgr.SetAdminIdentity(adminUsername, adminEmail)

				// Bootstrap or sync configured admin account on startup
				ctx := context.Background()
				adminPW := cfg.Server.AdminPassword
				if adminPW == "" {
					adminPW = os.Getenv("COMPUTE_ADMIN_PASSWORD")
				}
				users, _ := queries.ListUsers(ctx)
				hasAdmin := false
				adminRoleCount := 0
				for _, u := range users {
					if u == nil {
						continue
					}
					if u.Role == "admin" {
						adminRoleCount++
					}
					if u.Username == adminUsername || strings.EqualFold(u.Email, adminEmail) || u.ID == "usr_system_admin" ||
						(u.Role == "admin" && (u.Username == "admin" || strings.EqualFold(u.Email, "admin@compute.local"))) {
						hasAdmin = true
						break
					}
				}
				if !hasAdmin && adminRoleCount == 1 {
					hasAdmin = true
				}
				if !hasAdmin && adminPW == "" {
					pwBytes := make([]byte, 32)
					if _, err := rand.Read(pwBytes); err != nil {
						panic("failed to generate secure random admin password: " + err.Error())
					}
					adminPW = hex.EncodeToString(pwBytes)
					credPath := filepath.Join(masterDir, "admin-password")
					if err := os.WriteFile(credPath, []byte(adminPW+"\n"), 0600); err != nil {
						log.Printf("[computed] Warning: no admin password configured and the one-time credential file could not be written: %v", err)
					} else {
						log.Printf("[computed] SECURITY NOTICE: no admin password configured; a one-time credential was written to %s (mode 0600). Set COMPUTE_ADMIN_PASSWORD to manage it explicitly.", credPath)
					}
				}
				if _, err := authMgr.EnsureAdmin(ctx, adminEmail, adminUsername, "Administrator", adminPW); err != nil {
					log.Printf("[computed] Warning: failed to bootstrap admin account (%v)", err)
				}
			} else {
				log.Printf("[computed] Warning: failed to load master key (%v)", err)
			}
		} else {
			log.Printf("[computed] Warning: failed to initialize auth store")
		}
	}

	var sandboxSvc *sandbox.Service
	if localRuntime {
		fcDrv := fcruntime.NewDriver(fcruntime.Config{
			FirecrackerBin: cfg.Server.FirecrackerBin,
			JailerBin:      cfg.Server.JailerBinary,
			ChrootBaseDir:  cfg.Server.JailerBaseDir,
			UseJailer:      cfg.Server.JailerEnabled,
			WorkDir:        cfg.Images.VMsDir,
		})
		qemuDrv := qemuruntime.NewDriver(qemuruntime.Config{
			WorkDir:            cfg.Images.VMsDir,
			AgentBinaryPath:    findComputeAgentBinary(),
			ResolveAgentBinary: findComputeAgentBinary,
		})
		podmanDrv := podmanruntime.New(podmanruntime.Config{
			WorkDir: cfg.Images.VMsDir,
		})
		sandboxSvc = sandbox.NewService(cruntime.NewRegistry(fcDrv, qemuDrv, podmanDrv))
	}

	var ipamCtrl *ipam.Controller
	if st != nil {
		ipamCtrl = ipam.NewController(st)
	}

	s := &Server{
		store:       st,
		vmMgr:       vmMgr,
		sandboxSvc:  sandboxSvc,
		ipamCtrl:    ipamCtrl,
		cfg:         cfg,
		mux:         http.NewServeMux(),
		workers:     workers,
		scheduler:   sched,
		jobRunner:   jobRunner,
		authMgr:     authMgr,
		metaStore:   metaStore,
		fcVersion:   fcVersion,
		eventSubs:   make(map[chan *db.AuditEvent]struct{}),
		wsClients:   make(map[*wsClient]struct{}),
		vmListCache: make(map[string]vmListEntry),
		tasks:       make(map[string]*taskRecord),
		rateLimiter: NewRateLimiter(cfg.Server),
	}

	// Create the backend operation queue up front so /queue and cluster
	// snapshot polling never race the first bulk request's lazy init.
	s.ensureOpQueue()

	var domains []string
	if cfg.Network.BaseDomain != "" {
		domains = append(domains, cfg.Network.BaseDomain)
	}
	// The DNS zones double as ingress wildcard zones so HTTP requests to
	// <sandbox>[.<port>][.<username>].<zone> route to guest ports.
	for _, zone := range cfg.DNSBaseDomains() {
		dup := false
		for _, d := range domains {
			if strings.EqualFold(d, zone) {
				dup = true
				break
			}
		}
		if !dup {
			domains = append(domains, zone)
		}
	}
	domains = append(domains, "preview.localhost", "compute.internal", "compute.dev", "localhost")

	s.serveTokenKey = network.ServeTokenKey(cfg.Server.ServeTokenKey, cfg.Server.AdminSecret)
	serveDomains := []string{}
	if d := cfg.ServeDomainResolved(); d != "" {
		serveDomains = append(serveDomains, d)
	}
	s.ingressProxy = network.NewIngressProxy(network.ProxyOptions{
		BaseDomains:      domains,
		ServeDomains:     serveDomains,
		ServeResolver:    s,
		ServeTokenKey:    s.serveTokenKey,
		AuthorizeBaseURL: s.authorizeBaseURL(),
		Resolver:         s,
		Auth: func(r *http.Request, ownerID string) bool {
			if !s.authEnabled() {
				return true
			}
			req, _, err := s.authenticateRequestIfNeeded(r)
			if err != nil {
				return false
			}
			return s.canAccessOwner(req, ownerID)
		},
		DialTarget: func(ctx context.Context, target *network.TargetInfo, networkName, addr string) (net.Conn, error) {
			if target != nil && target.WorkerID != "" && target.WorkerID != "nod_host_local" {
				if s.workers == nil {
					return nil, fmt.Errorf("worker registry not available")
				}
				return s.workers.OpenTunnel(ctx, target.WorkerID, addr)
			}
			if s.cfg.IsMasterOnly() {
				return nil, fmt.Errorf("ingress target has no assigned remote worker and daemon is running in master-only mode")
			}
			dialer := &net.Dialer{Timeout: 10 * time.Second}
			return dialer.DialContext(ctx, networkName, addr)
		},
	})

	s.configureAuthIntegrations()
	s.routes()
	s.servePorts = newServePortRegistry(s)
	if cfg.ServeMode() == "port" {
		s.servePorts.restore(context.Background())
	}
	if s.jobRunner != nil {
		s.jobRunner.SetOnUpdate(func() {
			s.broadcastClusterUpdate()
		})
	}
	return s
}

// persistAuditEvent writes an audit event to the durable audit trail. Unlike
// recordEvent it surfaces the write error so callers that require audit-before-
// execution can refuse to dispatch unaudited work.
func (s *Server) persistAuditEvent(auditEvt *db.AuditEvent) error {
	if auditEvt == nil {
		return errors.New("audit event is required")
	}
	st := s.getStore()
	if st == nil {
		return errors.New("audit store unavailable")
	}
	return st.SaveAuditEvent(context.Background(), auditEvt)
}

// publishAuditEvent fans a persisted audit event out to live subscribers and
// webhook consumers. Persistence is deliberately separate so a failed write can
// abort the operation before execution.
func (s *Server) publishAuditEvent(auditEvt *db.AuditEvent) {
	if auditEvt == nil {
		return
	}
	s.eventMu.RLock()
	for ch := range s.eventSubs {
		select {
		case ch <- auditEvt:
		default:
		}
	}
	s.eventMu.RUnlock()

	// Fan the event out to subscribed webhook endpoints without blocking the
	// API caller.
	s.deliverWebhooks(auditEvt)

	if auditEvt.Event != "ssh.tunnel_attempt" {
		s.broadcastClusterUpdate()
	}
}

func (s *Server) recordEvent(event, actor, target, status string, durationMs int, payload interface{}) *db.AuditEvent {
	if actor == "" {
		actor = "system"
	}
	if target == "" {
		target = "cluster"
	}
	if status == "" {
		status = "delivered"
	}
	if durationMs <= 0 {
		durationMs = 15
	}
	payloadStr := "{}"
	if payload != nil {
		if str, ok := payload.(string); ok {
			payloadStr = str
		} else if b, err := json.Marshal(payload); err == nil {
			payloadStr = string(b)
		}
	}
	auditEvt := &db.AuditEvent{
		ID:         "evt_" + strings.ReplaceAll(uuid.NewString()[:12], "-", ""),
		Timestamp:  time.Now().UTC(),
		Event:      event,
		Actor:      actor,
		Target:     target,
		Status:     status,
		DurationMs: durationMs,
		Payload:    payloadStr,
	}

	_ = s.persistAuditEvent(auditEvt)
	s.publishAuditEvent(auditEvt)
	return auditEvt
}

func (s *Server) addEventSubscriber(ch chan *db.AuditEvent) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if s.eventSubs == nil {
		s.eventSubs = make(map[chan *db.AuditEvent]struct{})
	}
	s.eventSubs[ch] = struct{}{}
}

func (s *Server) removeEventSubscriber(ch chan *db.AuditEvent) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	delete(s.eventSubs, ch)
}

func getActor(r *http.Request) string {
	if r != nil {
		if a := auth.GetAuth(r.Context()); a != nil {
			if a.User != nil && a.User.Username != "" {
				return a.User.Username
			}
			if a.APIKey != nil && a.APIKey.Prefix != "" {
				return "api_key:" + a.APIKey.Prefix
			}
			if a.AuthType == "admin_secret" {
				return "admin"
			}
		}
	}
	return "system"
}

func (s *Server) SetAuthManager(mgr *auth.Manager) {
	s.authMgr = mgr
	if mgr != nil {
		mgr.SetAdminIdentity(s.cfg.Server.AdminUsername, s.cfg.Server.AdminEmail)
	}
	s.configureAuthIntegrations()
}

// volumeAttachedToVM reports whether vol is attached to v for the same owner.
// Names are not globally unique, so owner scoping is required.
func volumeAttachedToVM(vol *db.Volume, v *db.VM) bool {
	if vol == nil || v == nil || vol.OwnerID != v.OwnerID {
		return false
	}
	if vol.AttachedVM == "" {
		return false
	}
	return vol.AttachedVM == v.Name || vol.AttachedVM == v.ID || (v.InternalID != "" && vol.AttachedVM == v.InternalID)
}

// portForwardTargetsVM reports whether pf targets v for the same owner.
func portForwardTargetsVM(pf *db.PortForward, v *db.VM) bool {
	if pf == nil || v == nil || pf.OwnerID != v.OwnerID {
		return false
	}
	if pf.VMName != "" && pf.VMName == v.Name {
		return true
	}
	return pf.VMID == v.Name || pf.VMID == v.ID || (v.InternalID != "" && pf.VMID == v.InternalID)
}

// mountAttachedVolumes mounts data volumes inside the guest after boot.
func (s *Server) mountAttachedVolumes(ctx context.Context, v *db.VM) {
	st := s.getStore()
	if st == nil || v == nil {
		return
	}
	vols, err := st.ListVolumes(ctx)
	if err != nil {
		return
	}
	index := 0
	for _, vol := range vols {
		if vol.Path == "" || !volumeAttachedToVM(vol, v) {
			continue
		}
		device := vol.DevicePath
		if device == "" {
			device = fmt.Sprintf("/dev/vd%c", 'b'+rune(index))
		}
		mountPoint := strings.TrimSpace(vol.MountPoint)
		if mountPoint == "" {
			mountPoint = "/mnt/data"
			if index > 0 {
				mountPoint = fmt.Sprintf("/mnt/data-%d", index+1)
			}
		}
		index++
		cmd := fmt.Sprintf("sudo mkdir -p %s && (mountpoint -q %s || sudo mount %s %s) && sudo chown 1000:1000 %s", mountPoint, mountPoint, device, mountPoint, mountPoint)
		var res *vm.ExecResponse
		var execErr error
		for attempt := 0; attempt < 5; attempt++ {
			res, execErr = s.execOnVM(ctx, v, vm.ExecRequest{Command: cmd, Timeout: 30}, nil)
			if execErr == nil && res != nil && res.ExitCode == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		if execErr != nil || res == nil || res.ExitCode != 0 {
			detail := ""
			if res != nil {
				detail = res.Stderr
			}
			log.Printf("[computed] could not mount volume %s at %s on %s: %v %s", vol.Name, mountPoint, v.Name, execErr, detail)
			continue
		}
		if vol.MountPoint != mountPoint {
			vol.MountPoint = mountPoint
			_ = st.SaveVolume(ctx, vol)
		}
	}
}

// applyPortForwardsForVM reopens the serve origins that belong to v after it
// starts (or after a daemon restart). HostPort holds the dedicated port-mode
// listener port; it is not a host DNAT port.
func (s *Server) applyPortForwardsForVM(ctx context.Context, v *db.VM) {
	st := s.getStore()
	if st == nil || v == nil {
		return
	}
	pfs, err := st.ListPortForwards(ctx)
	if err != nil {
		log.Printf("[computed] serve reconcile: list failed: %v", err)
		return
	}
	for _, pf := range pfs {
		if !portForwardTargetsVM(pf, v) {
			continue
		}
		if s.cfg.ServeMode() == "port" && s.servePorts != nil && pf.HostPort > 0 {
			port, err := s.servePorts.ensure(pf)
			if err != nil {
				log.Printf("[computed] serve %s: %v", pf.ID, err)
				continue
			}
			if port != pf.HostPort || pf.PublicURL == "" {
				pf.HostPort = port
				pf.PublicURL = s.serveURLFor("", port)
			}
		}
		if pf.Status != "active" {
			pf.Status = "active"
			_ = st.SavePortForward(ctx, pf)
		}
	}
}

// removePortForwardsForVM removes host rules for a sandbox. When deleteRecords
// is true the stored forwarding definitions are deleted too (sandbox deletion);
// otherwise they are kept as "pending" so a later start can re-install them.
func (s *Server) removePortForwardsForVM(ctx context.Context, v *db.VM, deleteRecords bool) {
	st := s.getStore()
	if st == nil || v == nil {
		return
	}
	pfs, err := st.ListPortForwards(ctx)
	if err != nil {
		return
	}
	for _, pf := range pfs {
		if !portForwardTargetsVM(pf, v) {
			continue
		}
		if deleteRecords {
			// Deleting the sandbox frees its serve origins; stopping it keeps
			// them so the URLs stay stable (requests return 503 while stopped).
			s.releaseServe(pf)
			_ = st.DeletePortForward(ctx, pf.ID)
			continue
		}
		if pf.Status != "pending" {
			pf.Status = "pending"
			_ = st.SavePortForward(ctx, pf)
		}
	}
}

// ReconcileRunningVMState re-applies post-boot guest state (data volume mounts
// and environment secrets) to sandboxes that are already running, including
// sandboxes restored automatically after a daemon or host restart.
func (s *Server) ReconcileRunningVMState(ctx context.Context) {
	if s.getStore() == nil {
		return
	}
	vms, err := s.listVMRecords(ctx)
	if err != nil {
		return
	}
	for _, v := range vms {
		if v.Status != db.StatusRunning {
			continue
		}
		s.mountAttachedVolumes(ctx, v)
		s.applyEnvironment(ctx, v)
	}
}

// ReconcilePortForwards re-installs stored host forwarding rules at startup so
// rules survive daemon restarts and host reboots.
func (s *Server) ReconcilePortForwards(ctx context.Context) {
	st := s.getStore()
	if st == nil {
		return
	}
	vms, err := s.listVMRecords(ctx)
	if err != nil {
		return
	}
	for _, v := range vms {
		if v.Status == db.StatusRunning {
			s.applyPortForwardsForVM(ctx, v)
		}
	}

	// Keep the UI honest: forwards whose sandbox is not running are pending.
	if pfs, err := st.ListPortForwards(ctx); err == nil {
		for _, pf := range pfs {
			v, _ := st.GetVMByOwner(ctx, pf.OwnerID, pf.VMID)
			if v == nil || v.Status != db.StatusRunning {
				if pf.Status != "pending" {
					pf.Status = "pending"
					_ = st.SavePortForward(ctx, pf)
				}
			}
		}
	}
}

func (s *Server) wrapAuth(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.Server.AuthEnabled {
			handler(w, r)
			return
		}
		// Auth is configured: never fall back to the legacy open mode when the
		// backend failed to initialize. Fail closed with a retryable error.
		if s.authUnavailable(w) {
			return
		}
		s.authMgr.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
			if !s.enforceCSRF(w, r) {
				return
			}
			if !s.enforceScope(w, r) {
				return
			}
			handler(w, r)
		})(w, r)
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("/api/v1/health", s.handleHealth)
	s.mux.HandleFunc("/api/v1/ready", s.handleReady)
	s.mux.HandleFunc("/api/v1/setup/status", s.handleSetupStatus)
	s.mux.HandleFunc("/api/v1/setup/bootstrap", s.wrapAuth(s.handleSetupBootstrap))
	s.mux.HandleFunc("/api/v1/version", s.handleVersion)
	s.mux.HandleFunc("/api/v1/serve/authorize", s.wrapAuth(s.handleServeAuthorize))
	s.mux.HandleFunc("/api/v1/stats", s.wrapAuth(s.handleStats))
	s.mux.HandleFunc("/api/v1/tiers", s.handleTiers)
	s.mux.HandleFunc("/api/v1/capabilities", s.wrapAuth(s.handleCapabilities))

	// Auth & Identity
	s.mux.HandleFunc("/api/v1/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("/api/v1/auth/signup", s.handleAuthSignup)
	s.mux.HandleFunc("/api/v1/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("/api/v1/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("/api/v1/auth/me", s.wrapAuth(s.handleAuthMe))
	s.mux.HandleFunc("/api/v1/auth/whoami", s.wrapAuth(s.handleAuthMe))
	s.mux.HandleFunc("/api/v1/auth/keys", s.wrapAuth(s.handleAuthKeys))
	s.mux.HandleFunc("/api/v1/auth/keys/", s.wrapAuth(s.handleAuthKeyActions))
	s.mux.HandleFunc("/api/v1/users", s.wrapAuth(s.handleUsers))
	s.mux.HandleFunc("/api/v1/users/", s.wrapAuth(s.handleUserActions))
	s.mux.HandleFunc("/api/v1/orgs", s.wrapAuth(s.handleOrgs))
	s.mux.HandleFunc("/api/v1/orgs/", s.wrapAuth(s.handleOrgActions))
	s.mux.HandleFunc("/api/v1/limits", s.wrapAuth(s.handleLimits))

	// Sandboxes / VMs
	s.mux.HandleFunc("/api/v1/vms", s.wrapAuth(s.handleVMs))
	s.mux.HandleFunc("/api/v1/vms/bulk-create", s.wrapAuth(s.handleBulkCreateVMs))
	s.mux.HandleFunc("/api/v1/vms/bulk-clone", s.wrapAuth(s.handleBulkCloneVMs))
	s.mux.HandleFunc("/api/v1/vms/bulk-delete", s.wrapAuth(s.handleBulkDeleteVMs))
	s.mux.HandleFunc("/api/v1/vms/bulk-action", s.wrapAuth(s.handleBulkActionVMs))
	s.mux.HandleFunc("/api/v1/vms/", s.wrapAuth(s.handleVMActions))
	s.mux.HandleFunc("/api/v1/sandboxes", s.wrapAuth(s.handleVMs))
	s.mux.HandleFunc("/api/v1/sandboxes/bulk-create", s.wrapAuth(s.handleBulkCreateVMs))
	s.mux.HandleFunc("/api/v1/sandboxes/bulk-clone", s.wrapAuth(s.handleBulkCloneVMs))
	s.mux.HandleFunc("/api/v1/sandboxes/bulk-delete", s.wrapAuth(s.handleBulkDeleteVMs))
	s.mux.HandleFunc("/api/v1/sandboxes/bulk-action", s.wrapAuth(s.handleBulkActionVMs))
	s.mux.HandleFunc("/api/v1/sandboxes/", s.wrapAuth(s.handleVMActions))

	// Asynchronous bulk task status
	s.mux.HandleFunc("/api/v1/tasks", s.wrapAuth(s.handleListTasks))
	s.mux.HandleFunc("/api/v1/tasks/", s.wrapAuth(s.handleGetTask))
	s.mux.HandleFunc("/api/v1/operations", s.wrapAuth(s.handleOperations))
	s.mux.HandleFunc("/api/v1/operations/", s.wrapAuth(s.handleOperations))

	s.mux.HandleFunc("/api/v1/queue", s.wrapAuth(s.handleQueue))
	s.mux.HandleFunc("/api/v1/config", s.wrapAuth(s.handleConfig))
	s.mux.HandleFunc("/api/v1/scheduler/policy", s.wrapAuth(s.handleSchedulerPolicy))
	s.mux.HandleFunc("/api/v1/network", s.wrapAuth(s.handleNetworkInfo))
	s.mux.HandleFunc("/api/v1/network/allocations", s.wrapAuth(s.handleNetworkAllocations))
	s.mux.HandleFunc("/api/v1/network/inspect/", s.wrapAuth(s.handleNetworkInspect))
	s.mux.HandleFunc("/api/v1/network/prune", s.wrapAuth(s.handleNetworkPrune))
	s.mux.HandleFunc("/api/v1/network/config", s.wrapAuth(s.handleNetworkConfig))
	s.mux.HandleFunc("/api/v1/networks", s.wrapAuth(s.handleNetworks))
	s.mux.HandleFunc("/api/v1/networks/", s.wrapAuth(s.handleNetworkActions))
	s.mux.HandleFunc("/api/v1/images", s.wrapAuth(s.handleImages))
	s.mux.HandleFunc("/api/v1/images/", s.wrapAuth(s.handleImageActions))
	s.mux.HandleFunc("/api/v1/templates", s.wrapAuth(s.handleTemplates))
	s.mux.HandleFunc("/api/v1/templates/", s.wrapAuth(s.handleTemplateActions))
	s.mux.HandleFunc("/api/v1/keys", s.wrapAuth(s.handleKeys))
	s.mux.HandleFunc("/api/v1/keys/", s.wrapAuth(s.handleKeyActions))
	s.mux.HandleFunc("/api/v1/ssh-keys", s.wrapAuth(s.handleKeys))
	s.mux.HandleFunc("/api/v1/ssh-keys/", s.wrapAuth(s.handleKeyActions))
	s.mux.HandleFunc("/api/v1/ws", s.wrapAuth(s.handleWS))
	s.mux.HandleFunc("/api/v1/worker/connect", s.handleWorkerConnect)
	s.mux.HandleFunc("/api/v1/worker-tokens", s.wrapAuth(s.handleWorkerTokens))
	s.mux.HandleFunc("/api/v1/worker-tokens/", s.wrapAuth(s.handleWorkerTokens))
	s.mux.HandleFunc("/api/v1/workers", s.wrapAuth(s.handleWorkers))
	s.mux.HandleFunc("/api/v1/workers/", s.wrapAuth(s.handleWorkerActions))
	s.mux.HandleFunc("/api/v1/workers/invites", s.wrapAuth(s.handleNodeInvites))
	s.mux.HandleFunc("/api/v1/workers/invites/", s.wrapAuth(s.handleNodeInviteActions))
	s.mux.HandleFunc("/api/v1/workers/reachability", s.wrapAuth(s.handleNodeReachability))
	s.mux.HandleFunc("/api/v1/workers/tailscale", s.wrapAuth(s.handleTailscaleStatus))
	s.mux.HandleFunc("/api/v1/workers/tailscale/serve", s.wrapAuth(s.handleTailscaleServeToggle))
	s.mux.HandleFunc("/api/v1/workers/join", s.handleNodeJoin)
	s.mux.HandleFunc("/api/v1/nodes", s.wrapAuth(s.handleWorkers))
	s.mux.HandleFunc("/api/v1/nodes/", s.wrapAuth(s.handleWorkerActions))
	s.mux.HandleFunc("/api/v1/nodes/invites", s.wrapAuth(s.handleNodeInvites))
	s.mux.HandleFunc("/api/v1/nodes/invites/", s.wrapAuth(s.handleNodeInviteActions))
	s.mux.HandleFunc("/api/v1/nodes/reachability", s.wrapAuth(s.handleNodeReachability))
	s.mux.HandleFunc("/api/v1/nodes/tailscale", s.wrapAuth(s.handleTailscaleStatus))
	s.mux.HandleFunc("/api/v1/nodes/tailscale/serve", s.wrapAuth(s.handleTailscaleServeToggle))
	s.mux.HandleFunc("/api/v1/nodes/join", s.handleNodeJoin)
	s.mux.HandleFunc("/join/install.sh", s.handleJoinInstallScript)
	s.mux.HandleFunc("/join/uninstall.sh", s.handleJoinUninstallScript)
	s.mux.HandleFunc("/downloads/", s.handleWorkerDownloads)
	s.mux.HandleFunc("/api/v1/pools", s.wrapAuth(s.handlePools))
	s.mux.HandleFunc("/api/v1/pools/", s.wrapAuth(s.handlePoolActions))
	s.mux.HandleFunc("/api/v1/jobs", s.wrapAuth(s.handleJobs))
	s.mux.HandleFunc("/api/v1/jobs/", s.wrapAuth(s.handleJobActions))
	s.mux.HandleFunc("/api/v1/ci/jobs/", s.wrapAuth(s.handleJobActions))
	s.mux.HandleFunc("/api/v1/ci/repos", s.wrapAuth(s.handleCIRepos))
	s.mux.HandleFunc("/api/v1/ci/repos/", s.wrapAuth(s.handleCIRepoActions))
	s.mux.HandleFunc("/api/v1/ci/webhooks/github", s.handleGitHubWebhook)
	s.mux.HandleFunc("/api/v1/ssh/", s.wrapAuth(s.handleSSHDirect))
	s.mux.HandleFunc("/", s.handleRoot)

	// Volumes
	s.mux.HandleFunc("/api/v1/volumes", s.wrapAuth(s.handleVolumes))
	s.mux.HandleFunc("/api/v1/volumes/", s.wrapAuth(s.handleVolumeActions))

	// Webhooks
	s.mux.HandleFunc("/api/v1/webhooks", s.wrapAuth(s.handleWebhooks))
	s.mux.HandleFunc("/api/v1/webhooks/", s.wrapAuth(s.handleWebhookActions))

	// OTel
	s.mux.HandleFunc("/api/v1/otel", s.wrapAuth(s.handleOTel))
	s.mux.HandleFunc("/api/v1/otel/test", s.wrapAuth(s.handleOTelTest))

	// Audit Events & SSE Stream
	s.mux.HandleFunc("/api/v1/events", s.wrapAuth(s.handleEvents))
	s.mux.HandleFunc("/api/v1/events/stream", s.wrapAuth(s.handleEventsStream))
	s.mux.HandleFunc("/api/v1/audit", s.wrapAuth(s.handleEvents))
	s.mux.HandleFunc("/api/v1/audit/events", s.wrapAuth(s.handleEvents))

	// Scoped Access API Keys
	s.mux.HandleFunc("/api/v1/api-keys", s.wrapAuth(s.handleAccessAPIKeys))
	s.mux.HandleFunc("/api/v1/api-keys/", s.wrapAuth(s.handleAccessAPIKeyActions))
	s.mux.HandleFunc("/api/v1/access/api-keys", s.wrapAuth(s.handleAccessAPIKeys))
	s.mux.HandleFunc("/api/v1/access/api-keys/", s.wrapAuth(s.handleAccessAPIKeyActions))

	// Environments (profile settings) & Project Environments (declarative compute.json cache)
	s.mux.HandleFunc("/api/v1/environments", s.wrapAuth(s.handleEnvironments))
	s.mux.HandleFunc("/api/v1/environments/", s.wrapAuth(s.handleEnvironmentActions))
	s.mux.HandleFunc("/api/v1/project-envs", s.wrapAuth(s.handleProjectEnvs))
	s.mux.HandleFunc("/api/v1/project-envs/", s.wrapAuth(s.handleProjectEnvActions))

	// Admin Resource Monitoring
	s.mux.HandleFunc("/api/v1/admin/resources", s.wrapAuth(s.handleAdminResources))

	// Port Forwards
	s.mux.HandleFunc("/api/v1/network/port-forwards", s.wrapAuth(s.handlePortForwards))
	s.mux.HandleFunc("/api/v1/network/port-forwards/", s.wrapAuth(s.handlePortForwardActions))

	// DNS responder status (sandbox hostname routing)
	s.mux.HandleFunc("/api/v1/dns/status", s.wrapAuth(s.handleDNSStatus))
}

func (s *Server) SetGUIHandler(h http.Handler) {
	s.guiHandler = h
}

func (s *Server) SetSetupManager(m *SetupManager) {
	s.setupMgr = m
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if s.guiHandler != nil {
		s.guiHandler.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// ResolveTarget resolves target microVM details for the unified ingress reverse proxy.
func (s *Server) ResolveTarget(ctx context.Context, idOrName string) (*network.TargetInfo, error) {
	if s.getStore() == nil {
		return nil, fmt.Errorf("store not available")
	}
	v, err := s.getVMRecord(ctx, idOrName)
	if err != nil || v == nil {
		return nil, fmt.Errorf("sandbox %q not found", idOrName)
	}
	return &network.TargetInfo{
		ID:        v.ID,
		Name:      v.Name,
		OwnerID:   v.OwnerID,
		Status:    string(v.Status),
		IPAddress: v.IPAddress,
		WorkerID:  v.WorkerID,
	}, nil
}

// ResolveTargetForOwner resolves a sandbox within a specific owner's
// namespace, backing the "<sandbox>.<username>.<zone>" ingress wildcard form.
// ownerLabel is the username DNS label; the resolved VM must belong to that
// user (or their personal organization), keeping tenant isolation intact.
func (s *Server) ResolveTargetForOwner(ctx context.Context, idOrName, ownerLabel string) (*network.TargetInfo, error) {
	if s.getStore() == nil {
		return nil, fmt.Errorf("store not available")
	}
	if strings.TrimSpace(idOrName) == "" || strings.TrimSpace(ownerLabel) == "" {
		return nil, fmt.Errorf("sandbox %q not found", idOrName)
	}

	var ownerIDs []string
	if !s.authEnabled() {
		ownerIDs = []string{"default"}
	} else {
		user, ok := s.dnsUserForLabel(ownerLabel)
		if !ok {
			return nil, fmt.Errorf("unknown owner %q", ownerLabel)
		}
		ownerIDs = []string{user.ID, auth.PersonalOrgID(user.ID)}
	}

	want := strings.ToLower(strings.TrimSpace(idOrName))
	for _, v := range s.listVMsForOwnersCached(ctx, ownerIDs) {
		if v == nil {
			continue
		}
		if strings.EqualFold(v.Name, idOrName) || strings.EqualFold(v.ID, idOrName) ||
			strings.EqualFold(v.InternalID, idOrName) || sandboxLabelForVM(v) == want {
			return &network.TargetInfo{
				ID:        v.ID,
				Name:      v.Name,
				OwnerID:   v.OwnerID,
				Status:    string(v.Status),
				IPAddress: v.IPAddress,
				WorkerID:  v.WorkerID,
			}, nil
		}
	}
	return nil, fmt.Errorf("sandbox %q not found", idOrName)
}

// IsPortPublic checks whether a given guest port on a VM is configured for public exposure.
func (s *Server) IsPortPublic(ctx context.Context, idOrName string, port int) bool {
	if st := s.getStore(); st != nil {
		if st.IsPortForwardPublic(ctx, idOrName, port) {
			return true
		}
	}
	return false
}

// IsPortPublicForOwner checks whether a given guest port on a VM owned by ownerID
// is configured for public exposure.
func (s *Server) IsPortPublicForOwner(ctx context.Context, ownerID, idOrName string, port int) bool {
	if st := s.getStore(); st != nil {
		if st.IsPortForwardPublicForOwner(ctx, ownerID, idOrName, port) {
			return true
		}
	}
	return false
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.ingressProxy != nil && s.ingressProxy.ShouldHandle(r) {
		s.ingressProxy.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("Upgrade") == "" {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("Upgrade") == "" {
		w.Header().Set("Content-Type", "application/json")
		// Reject explicitly unsupported non-JSON Content-Type on JSON API mutation routes.
		if (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) && r.ContentLength > 0 {
			ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
			pathLower := strings.ToLower(r.URL.Path)
			isBinaryOrWebhook := strings.Contains(pathLower, "/files") ||
				strings.Contains(pathLower, "/upload") ||
				strings.Contains(pathLower, "/import") ||
				strings.Contains(pathLower, "/webhooks") ||
				strings.Contains(pathLower, "/github")
			if ct != "" && ct != "application/json" && !strings.HasSuffix(ct, "+json") && !isBinaryOrWebhook {
				httpError(w, fmt.Sprintf("unsupported media type %q: expected application/json", ct), http.StatusUnsupportedMediaType)
				return
			}
		}
	}

	// Rate limiting on API routes
	if s.rateLimiter != nil {
		if allowed, retryAfter := s.rateLimiter.Allow(r); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter)))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate limit exceeded"})
			return
		}
	}

	// Request body size limits on API routes
	if strings.HasPrefix(r.URL.Path, "/api/") && r.Body != nil && r.Header.Get("Upgrade") == "" {
		limit := int64(4 << 20) // 4 MiB default
		pathLower := strings.ToLower(r.URL.Path)
		if strings.Contains(pathLower, "/files") ||
			strings.Contains(pathLower, "/upload") ||
			strings.Contains(pathLower, "/import") ||
			strings.Contains(pathLower, "/restore") ||
			strings.Contains(pathLower, "/snapshot") ||
			strings.Contains(pathLower, "/save-state") ||
			strings.Contains(pathLower, "/volumes") {
			limit = 512 << 20 // 512 MiB bulk limit
		}
		if r.ContentLength > limit {
			httpError(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]string{
		"status":  "ok",
		"mode":    s.cfg.EffectiveMode(),
		"version": version.Version,
		"name":    "Compute Daemon",
	}
	if s.setupMgr != nil {
		resp["setup_status"] = s.setupMgr.Status().State
	}
	json.NewEncoder(w).Encode(resp)
}

// handleReady is the readiness probe: it verifies that the host can actually
// run sandboxes (or in master mode that the control-plane database is healthy)
// and returns 503 with remediation when a critical component is missing.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	report := doctor.Run(s.cfg)
	if s.setupMgr != nil && !s.cfg.IsMasterOnly() {
		bootCheck := s.setupMgr.DoctorCheck()
		report.Checks = append(report.Checks, bootCheck)
		if !bootCheck.OK && bootCheck.Severity == doctor.Critical {
			report.OK = false
		}
	}
	if s.cfg.IsMasterOnly() && s.workers != nil {
		readyWorkers := 0
		connectedWorkers := 0
		workersWithUnreadyRuntimes := 0
		for _, wrk := range s.workers.List() {
			if wrk == nil {
				continue
			}
			connectedWorkers++
			_, status, _, caps, _ := wrk.SnapshotState()
			if status == "ready" {
				readyWorkers++
				if workerHasNoReadyRuntimes(caps) {
					workersWithUnreadyRuntimes++
				}
			}
		}
		if readyWorkers > 0 {
			report.Checks = append(report.Checks, doctor.Check{
				Name:     "workers",
				OK:       true,
				Severity: doctor.Info,
				Detail:   fmt.Sprintf("%d ready worker node(s) connected (%d total)", readyWorkers, connectedWorkers),
			})
			if workersWithUnreadyRuntimes > 0 {
				report.Checks = append(report.Checks, doctor.Check{
					Name:        "worker_runtimes",
					OK:          false,
					Severity:    doctor.Warning,
					Detail:      fmt.Sprintf("%d of %d ready worker node(s) have no available sandboxing runtimes yet", workersWithUnreadyRuntimes, readyWorkers),
					Remediation: "Provision runtimes and base images on each worker: compute node setup <name> --runtimes firecracker,qemu,podman --base-images --wait",
				})
			}
		} else {
			report.Checks = append(report.Checks, doctor.Check{
				Name:        "workers",
				OK:          false,
				Severity:    doctor.Warning,
				Detail:      "no ready worker nodes connected",
				Remediation: "Invite a worker node (`compute node invite --wait`, or click Add Worker in the Web Dashboard) and run the printed command on a Linux host.",
			})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if !report.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(report)
}

func workerHasNoReadyRuntimes(caps map[string]interface{}) bool {
	if len(caps) == 0 {
		return false
	}
	if rtMap, ok := caps["runtimes"].(map[string]interface{}); ok && len(rtMap) > 0 {
		for _, raw := range rtMap {
			if m, ok := raw.(map[string]interface{}); ok {
				if avail, ok := m["available"].(bool); ok && avail {
					return false
				}
			}
		}
		return true
	}
	if rtMap, ok := caps["runtimes"].(map[string]api.RuntimeCapability); ok && len(rtMap) > 0 {
		for _, rc := range rtMap {
			if rc.Available {
				return false
			}
		}
		return true
	}
	if rr, ok := caps["runtime_ready"].(bool); ok && !rr {
		return true
	}
	return false
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Advertise the externally reachable base URL so CLI clients can print
	// absolute preview links even when they reach the daemon over loopback.
	info := struct {
		version.Info
		Mode      string `json:"mode,omitempty"`
		PublicURL string `json:"public_url,omitempty"`
	}{
		Info:      version.Get("computed", "Compute Daemon"),
		Mode:      s.cfg.EffectiveMode(),
		PublicURL: s.cfg.Server.NormalizedPublicURL(),
	}
	_ = json.NewEncoder(w).Encode(info)
}

func (s *Server) handleTiers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	json.NewEncoder(w).Encode(config.GetSupportedTiers())
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, isAdmin := s.currentOwnerID(r)
	json.NewEncoder(w).Encode(s.safeConfig(isAdmin))
}

func isJobQueueItem(q *vm.QueueItem) bool {
	if q == nil {
		return true
	}
	if q.OwnerID == "jobs" {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(q.VMName))
	id := strings.ToLower(strings.TrimSpace(q.VMID))
	return strings.HasPrefix(name, "job-") || strings.HasPrefix(id, "job-")
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawQueue, err := s.getQueueItems(r.Context())
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, isAdmin := s.currentOwnerID(r)
	var owners map[string]bool
	if !isAdmin {
		owners = s.accessibleOwnerSet(r)
	}
	queue := make([]*vm.QueueItem, 0, len(rawQueue))
	for _, q := range rawQueue {
		if isJobQueueItem(q) {
			continue
		}
		if !isAdmin && !owners[q.OwnerID] {
			continue
		}
		queue = append(queue, q)
	}
	stats := s.nonJobStats(r.Context(), r)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"queued_vms":          queue,
		"count":               len(queue),
		"backend_ops_pending": s.backendOpPending(),
		"running_vms":         stats.RunningVMs,
		"running_vcpus":       stats.RunningVCPUs,
		"running_mem_mb":      stats.RunningMemoryMB,
		"resource_limits":     s.resourceLimits(),
	})
}

func (s *Server) nonJobStats(ctx context.Context, r *http.Request) *vm.StatsResult {
	stats, err := s.getStatsResult(ctx)
	if err != nil || stats == nil {
		stats = &vm.StatsResult{}
	}
	if vms, vErr := s.listAccessibleVMs(ctx, r); vErr == nil {
		sub := snapshotStats(vms, s.resourceLimits())
		stats.TotalVMs = sub.TotalVMs
		stats.RunningVMs = sub.RunningVMs
		stats.StoppedVMs = sub.StoppedVMs
		stats.CreatedVMs = sub.CreatedVMs
		stats.QueuedVMs = sub.QueuedVMs
		stats.SnapshottedVMs = sub.SnapshottedVMs
		stats.TotalVCPUs = sub.TotalVCPUs
		stats.TotalMemoryMB = sub.TotalMemoryMB
		stats.RunningVCPUs = sub.RunningVCPUs
		stats.RunningMemoryMB = sub.RunningMemoryMB
	}
	return stats
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, err := s.getStatsResult(r.Context()); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(s.nonJobStats(r.Context(), r))
}

func (s *Server) handleNetworkInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	info, err := s.getNetworkInfo(r.Context())
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(info)
}

func isJobNetworkAllocation(a *db.NetworkAllocation) bool {
	if a == nil {
		return true
	}
	if a.OwnerID == "jobs" {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(a.VMName))
	id := strings.ToLower(strings.TrimSpace(a.VMID))
	return strings.HasPrefix(name, "job-") || strings.HasPrefix(id, "job-")
}

func (s *Server) handleNetworkAllocations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	rawAllocs, err := st.GetNetworkAllocations(r.Context())
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, isAdmin := s.currentOwnerID(r)
	var owners map[string]bool
	if !isAdmin {
		owners = s.accessibleOwnerSet(r)
	}
	allocs := make([]*db.NetworkAllocation, 0, len(rawAllocs))
	for _, a := range rawAllocs {
		if isJobNetworkAllocation(a) {
			continue
		}
		if !isAdmin && !owners[a.OwnerID] {
			continue
		}
		allocs = append(allocs, a)
	}
	json.NewEncoder(w).Encode(allocs)
}

func (s *Server) handleNetworkInspect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/network/inspect/")
	vmID := strings.Trim(path, "/")
	if vmID == "" {
		httpError(w, "missing vm id", http.StatusBadRequest)
		return
	}
	v, err := s.resolveAccessibleVM(r.Context(), r, vmID)
	if err != nil || v == nil {
		httpError(w, "vm not found", http.StatusNotFound)
		return
	}
	if vm.IsRemoteVM(v) || !s.hasLocalRuntime() {
		reachable := false
		connStatus := "Not reachable (VM is not running)"
		if v.Status == db.StatusRunning {
			if v.IPAddress == "dhcp" || v.IPAddress == "" {
				connStatus = "Dynamic IP awaiting DHCP lease confirmation"
			} else {
				probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				conn, probeErr := s.dialVMAddress(probeCtx, v, "tcp", resolveVMSSHAddr(v, "22"))
				cancel()
				if probeErr == nil {
					_ = conn.Close()
					reachable = true
					connStatus = "Reachable via daemon tunnel (SSH port 22 OPEN)"
				} else {
					connStatus = fmt.Sprintf("Unreachable (SSH port 22 closed or unresponsive: %v)", probeErr)
				}
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"vm_id":             v.ID,
			"name":              v.Name,
			"worker_id":         v.WorkerID,
			"status":            v.Status,
			"ip_address":        v.IPAddress,
			"mac_address":       v.MACAddress,
			"tap_device":        v.TAPDevice,
			"public_ip":         v.PublicIP,
			"public_ip_enabled": v.PublicIPEnabled,
			"network_isolation": v.NetworkIsolation,
			"reachable":         reachable,
			"connectivity":      connStatus,
		})
		return
	}
	// Inspect by unique internal ID and verify the resolved VM's owner so a
	// duplicate name can never expose another tenant's network metadata.
	res, err := s.vmMgr.InspectNetworkForOwner(r.Context(), vmIdentifier(v), v.OwnerID)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(res)
}

// waitGuestSSH polls the guest SSH port until it accepts connections or the
// timeout elapses. It makes "sandbox start" return a genuinely usable VM.
func (s *Server) waitGuestSSH(ctx context.Context, v *db.VM, timeout time.Duration) {
	if v == nil || v.IPAddress == "" || v.IPAddress == "dhcp" {
		return
	}
	addr := net.JoinHostPort(v.IPAddress, "22")
	dialTimeout := 500 * time.Millisecond
	if vm.IsRemoteVM(v) {
		dialTimeout = 2 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		conn, err := s.dialVMAddress(dialCtx, v, "tcp", addr)
		cancel()
		if err == nil {
			_ = conn.Close()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// waitGuestReady waits until either the guest's vsock compute-agent responds
// or TCP port 22 accepts connections.
func (s *Server) waitGuestReady(ctx context.Context, v *db.VM, timeout time.Duration) {
	if v == nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !vm.IsRemoteVM(v) && s.vmMgr != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			res, err := s.vmMgr.ExecVM(probeCtx, vmIdentifier(v), vm.ExecRequest{Command: "true", Timeout: 2})
			cancel()
			if err == nil && res != nil && res.ExitCode == 0 {
				return
			}
		}
		if v.IPAddress != "" && v.IPAddress != "dhcp" {
			dialCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			conn, err := s.dialVMAddress(dialCtx, v, "tcp", net.JoinHostPort(v.IPAddress, "22"))
			cancel()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *Server) hasAttachedVolumes(ctx context.Context, v *db.VM) bool {
	st := s.getStore()
	if st == nil || v == nil {
		return false
	}
	if vols, err := st.ListVolumes(ctx); err == nil {
		for _, vol := range vols {
			if vol.Path != "" && volumeAttachedToVM(vol, v) {
				return true
			}
		}
	}
	return false
}

func (s *Server) hasPostBootEnvironment(ctx context.Context, v *db.VM) bool {
	st := s.getStore()
	if st == nil || v == nil {
		return false
	}
	if envs, err := st.ListEnvironmentsByOwner(ctx, v.OwnerID); err == nil && len(envs) > 0 {
		for _, env := range envs {
			if (env.SecretsEnabled && strings.TrimSpace(env.Secrets) != "") ||
				(env.GitHubReposEnabled && len(env.GitHubRepos) > 0) {
				return true
			}
		}
	}
	return false
}

func (s *Server) needsPostBootSSHSetup(ctx context.Context, v *db.VM) bool {
	return s.hasAttachedVolumes(ctx, v) || s.hasPostBootEnvironment(ctx, v)
}

// schedulePostBootSetup applies host-side port forwards immediately, mounts any
// attached ext4/xfs data volumes synchronously before boot completion returns so
// callers never race an unmounted /mnt/data, and injects environment profiles.
func (s *Server) schedulePostBootSetup(ctx context.Context, v *db.VM) {
	if v == nil {
		return
	}
	s.applyPortForwardsForVM(ctx, v)
	hasVols := s.hasAttachedVolumes(ctx, v)
	hasEnv := s.hasPostBootEnvironment(ctx, v)
	if !hasVols && !hasEnv {
		return
	}

	// Mount attached volumes synchronously for live VMs so /mnt/data is mounted
	// before start/create returns "running".
	if hasVols && (vm.IsRemoteVM(v) || (v.PID > 0 && v.SocketPath != "")) {
		mountCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		s.waitGuestReady(mountCtx, v, 25*time.Second)
		s.mountAttachedVolumes(mountCtx, v)
		cancel()
		if !hasEnv {
			return
		}
		vmCopy := *v
		go func() {
			bgCtx, bgCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer bgCancel()
			s.applyEnvironment(bgCtx, &vmCopy)
		}()
		return
	}

	vmCopy := *v
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		s.waitGuestSSH(bgCtx, &vmCopy, 30*time.Second)
		if hasVols {
			s.mountAttachedVolumes(bgCtx, &vmCopy)
		}
		if hasEnv {
			s.applyEnvironment(bgCtx, &vmCopy)
		}
	}()
}

// runPostBootScripts executes startup bash script and/or build command sequentially inside
// a sandbox after it boots, streaming execution output to the sandbox's feedback tracker,
// updating VM status dynamically (running_startup_script -> running_build_script -> running),
// and logging execution results to audit events.
func (s *Server) runPostBootScripts(ctx context.Context, v *db.VM, startupScript, buildCommand, execUser string) {
	if v == nil {
		return
	}
	startupScript = strings.TrimSpace(startupScript)
	buildCommand = strings.TrimSpace(buildCommand)
	if startupScript == "" && buildCommand == "" {
		return
	}

	vmCopy := *v
	if execUser == "" {
		execUser = "compute"
	}
	tracker := s.getOrCreateFeedbackTracker(vmCopy.ID)

	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		defer tracker.finish()

		checkVMActive := func() (*db.VM, bool) {
			if s.getStore() == nil {
				return nil, true
			}
			cur, err := s.getVMRecord(bgCtx, vmCopy.ID)
			if err != nil || cur == nil {
				tracker.emit([]byte("\r\n\x1b[33m[Compute Notice]\x1b[0m Sandbox was deleted; terminating post-boot script execution.\r\n"))
				return nil, false
			}
			if cur.Status == db.StatusStopped {
				tracker.emit([]byte("\r\n\x1b[33m[Compute Notice]\x1b[0m Sandbox was stopped; terminating post-boot script execution.\r\n"))
				return cur, false
			}
			return cur, true
		}

		// Wait for guest SSH daemon to be reachable
		s.waitGuestSSH(bgCtx, &vmCopy, 45*time.Second)

		if _, ok := checkVMActive(); !ok {
			return
		}

		// 1. Startup Script (if configured)
		if startupScript != "" {
			cur, ok := checkVMActive()
			if !ok {
				return
			}
			cur.Status = db.StatusRunningStartupScript
			_ = s.saveVMRecord(bgCtx, cur)
			s.broadcastClusterUpdate()

			tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[36;1m[Compute Startup]\x1b[0m Executing startup script (%d bytes) in /bin/bash...\r\n", len(startupScript))))

			start := time.Now()
			stopNotify := make(chan struct{})
			go func(start time.Time) {
				ticker := time.NewTicker(60 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-stopNotify:
						return
					case <-bgCtx.Done():
						return
					case t := <-ticker.C:
						elapsed := t.Sub(start).Round(time.Second)
						tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[33;1m[Compute Notice]\x1b[0m Startup script is still in progress (%s elapsed). Real long-running operations will continue uninterrupted. If this script is hanging or stuck, you can stop or delete this sandbox at any time.\r\n", elapsed.String())))
					}
				}
			}(start)

			b64Script := base64.StdEncoding.EncodeToString([]byte(startupScript))
			execCmd := fmt.Sprintf("mkdir -p /var/lib/compute && printf '%%s' '%s' | base64 -d > /var/lib/compute/startup-script.sh && chmod +x /var/lib/compute/startup-script.sh && /bin/bash /var/lib/compute/startup-script.sh 2>&1 | tee /var/log/startup-script.log", b64Script)

			var exitCode int
			var scriptStdout, scriptStderr string
			if vm.IsRemoteVM(&vmCopy) {
				var remoteRes vm.ExecResponse
				err := s.workers.CallRPC(bgCtx, vmCopy.WorkerID, "vm.exec", api.WorkerVMExecRequest{
					VMID:           s.remoteVMTargetID(&vmCopy),
					Command:        execCmd,
					User:           "root",
					TimeoutSeconds: 0,
				}, &remoteRes)
				if err != nil {
					exitCode = 1
					scriptStderr = err.Error()
					tracker.emit([]byte(fmt.Sprintf("\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				} else {
					exitCode = remoteRes.ExitCode
					scriptStdout = remoteRes.Stdout
					scriptStderr = remoteRes.Stderr
					tracker.emit([]byte(scriptStdout + scriptStderr))
				}
			} else if isDriverManagedVM(&vmCopy) {
				res, err := s.execLocalDriverSandbox(bgCtx, &vmCopy, vm.ExecRequest{
					Command: execCmd,
					User:    "root",
					Timeout: 0,
				}, nil)
				if err != nil {
					exitCode = 1
					scriptStderr = err.Error()
					tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				} else if res != nil {
					exitCode = res.ExitCode
					scriptStdout = res.Stdout
					scriptStderr = res.Stderr
					tracker.emit([]byte(scriptStdout + scriptStderr))
				}
			} else {
				err := s.vmMgr.ExecVMStream(bgCtx, vmCopy.ID, vm.ExecRequest{
					Command: execCmd,
					User:    "root",
					Timeout: 0,
				}, func(ev vm.ExecStreamEvent) error {
					tracker.emit([]byte(ev.Data))
					if ev.Stream == "stderr" {
						scriptStderr += ev.Data
					} else {
						scriptStdout += ev.Data
					}
					return nil
				})
				if err != nil {
					exitCode = 1
					if scriptStderr == "" {
						scriptStderr = err.Error()
					}
					tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				}
			}
			close(stopNotify)

			durMs := int(time.Since(start).Milliseconds())
			status := "succeeded"
			if exitCode != 0 {
				status = "failed"
				tracker.emit([]byte(fmt.Sprintf("\x1b[31;1m[Compute Startup Failed]\x1b[0m Startup script exited with code %d\r\n", exitCode)))
			} else {
				tracker.emit([]byte("\x1b[32m[Compute Startup]\x1b[0m Startup script finished successfully.\r\n"))
			}

			s.recordEvent("sandbox.startup_script_executed", "system", vmCopy.ID, status, durMs, map[string]interface{}{
				"script_size": len(startupScript),
				"user":        "root",
				"exit_code":   exitCode,
				"stdout":      scriptStdout,
				"stderr":      scriptStderr,
			})

			if _, ok := checkVMActive(); !ok {
				return
			}
		}

		// 2. Build Command / Script (if configured)
		if buildCommand != "" {
			cur, ok := checkVMActive()
			if !ok {
				return
			}
			cur.Status = db.StatusRunningBuildScript
			_ = s.saveVMRecord(bgCtx, cur)
			s.broadcastClusterUpdate()

			tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[36;1m[Compute Build]\x1b[0m Executing build script: %s\r\n", buildCommand)))

			start := time.Now()
			stopNotify := make(chan struct{})
			go func(start time.Time) {
				ticker := time.NewTicker(60 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-stopNotify:
						return
					case <-bgCtx.Done():
						return
					case t := <-ticker.C:
						elapsed := t.Sub(start).Round(time.Second)
						tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[33;1m[Compute Notice]\x1b[0m Build command is still in progress (%s elapsed). Real long-running operations will continue uninterrupted. If this script is hanging or stuck, you can stop or delete this sandbox at any time.\r\n", elapsed.String())))
					}
				}
			}(start)

			var exitCode int
			var buildStdout, buildStderr string
			if vm.IsRemoteVM(&vmCopy) {
				var remoteRes vm.ExecResponse
				err := s.workers.CallRPC(bgCtx, vmCopy.WorkerID, "vm.exec", api.WorkerVMExecRequest{
					VMID:           s.remoteVMTargetID(&vmCopy),
					Command:        buildCommand,
					User:           execUser,
					TimeoutSeconds: 0,
				}, &remoteRes)
				if err != nil {
					exitCode = 1
					buildStderr = err.Error()
					tracker.emit([]byte(fmt.Sprintf("\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				} else {
					exitCode = remoteRes.ExitCode
					buildStdout = remoteRes.Stdout
					buildStderr = remoteRes.Stderr
					tracker.emit([]byte(buildStdout + buildStderr))
				}
			} else if isDriverManagedVM(&vmCopy) {
				res, err := s.execLocalDriverSandbox(bgCtx, &vmCopy, vm.ExecRequest{
					Command: buildCommand,
					User:    execUser,
					Timeout: 0,
				}, nil)
				if err != nil {
					exitCode = 1
					buildStderr = err.Error()
					tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				} else if res != nil {
					exitCode = res.ExitCode
					buildStdout = res.Stdout
					buildStderr = res.Stderr
					tracker.emit([]byte(buildStdout + buildStderr))
				}
			} else {
				err := s.vmMgr.ExecVMStream(bgCtx, vmCopy.ID, vm.ExecRequest{
					Command: buildCommand,
					User:    execUser,
					Timeout: 0,
				}, func(ev vm.ExecStreamEvent) error {
					tracker.emit([]byte(ev.Data))
					if ev.Stream == "stderr" {
						buildStderr += ev.Data
					} else {
						buildStdout += ev.Data
					}
					return nil
				})
				if err != nil {
					exitCode = 1
					if buildStderr == "" {
						buildStderr = err.Error()
					}
					tracker.emit([]byte(fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m %v\r\n", err)))
				}
			}
			close(stopNotify)

			durMs := int(time.Since(start).Milliseconds())
			status := "succeeded"
			if exitCode != 0 {
				status = "failed"
				tracker.emit([]byte(fmt.Sprintf("\x1b[31;1m[Compute Build Failed]\x1b[0m Build script exited with code %d\r\n", exitCode)))
			} else {
				tracker.emit([]byte("\x1b[32m[Compute Build]\x1b[0m Build script finished successfully.\r\n"))
			}

			s.recordEvent("sandbox.build_command_executed", "system", vmCopy.ID, status, durMs, map[string]interface{}{
				"command":   buildCommand,
				"user":      execUser,
				"exit_code": exitCode,
				"stdout":    buildStdout,
				"stderr":    buildStderr,
			})

			if _, ok := checkVMActive(); !ok {
				return
			}
		}

		// 3. Mark VM as fully running
		cur, ok := checkVMActive()
		if !ok {
			return
		}
		cur.Status = db.StatusRunning
		_ = s.saveVMRecord(bgCtx, cur)
		tracker.emit([]byte("\r\n\x1b[32;1m[Compute Ready]\x1b[0m All scripts finished. Opening interactive SSH terminal...\r\n\r\n"))
		s.broadcastClusterUpdate()

		// Clean up tracker after 5 minutes
		time.AfterFunc(5*time.Minute, func() {
			s.feedbackTrackers.Delete(vmCopy.ID)
		})
	}()
}

// schedulePostBootBuildCommand executes an initial build command/script inside
// a sandbox after it boots and logs the execution output to audit events.
func (s *Server) schedulePostBootBuildCommand(ctx context.Context, v *db.VM, cmd string, user string) {
	s.runPostBootScripts(ctx, v, "", cmd, user)
}

// schedulePostBootStartupScript executes a startup bash script inside a sandbox
// after it boots and logs the execution output to audit events.
func (s *Server) schedulePostBootStartupScript(ctx context.Context, v *db.VM, script string, user string) {
	s.runPostBootScripts(ctx, v, script, "", user)
}

func (s *Server) handleNetworkPrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireAdminAccess(w, r) {
		return
	}
	if !s.hasLocalRuntime() {
		httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
		return
	}
	pruned, err := s.vmMgr.ReconcileAndPrune(r.Context())
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pruned == nil {
		pruned = []string{}
	}
	s.broadcastClusterUpdate()
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "ok",
		"pruned_taps": pruned,
	})
}

func (s *Server) handleNetworkConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.networkConfig()
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handleVMs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		vms, err := s.listAccessibleVMs(ctx, r)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if vms == nil {
			vms = []*db.VM{}
		}
		s.decorateVMHostnames(vms)
		json.NewEncoder(w).Encode(vms)

	case http.MethodPost:
		rawBody, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			httpError(w, "invalid request payload: "+readErr.Error(), http.StatusBadRequest)
			return
		}
		var req vm.CreateRequest
		if err := json.Unmarshal(rawBody, &req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		var rawFields map[string]json.RawMessage
		if json.Unmarshal(rawBody, &rawFields) == nil {
			if _, has := rawFields["vcpus"]; has && req.VCPUs <= 0 {
				httpError(w, fmt.Sprintf("invalid vcpus '%d': must be greater than 0", req.VCPUs), http.StatusBadRequest)
				return
			}
			if _, has := rawFields["memory_mb"]; has && req.MemoryMB <= 0 {
				httpError(w, fmt.Sprintf("invalid memory_mb '%d': must be greater than 0", req.MemoryMB), http.StatusBadRequest)
				return
			}
			if _, has := rawFields["disk_mb"]; has && req.DiskMB <= 0 {
				httpError(w, fmt.Sprintf("invalid disk_mb '%d': must be greater than 0", req.DiskMB), http.StatusBadRequest)
				return
			}
			if _, has := rawFields["disk_gb"]; has && req.DiskGB <= 0 {
				httpError(w, fmt.Sprintf("invalid disk_gb '%d': must be greater than 0", req.DiskGB), http.StatusBadRequest)
				return
			}
		}
		ownerID, isAdmin, ok := s.authorizeCreateRequest(w, r, &req)
		if !ok {
			return
		}
		if err := s.validateCreateItem(ctx, r, ownerID, isAdmin, req.AuthorizedOwnerIDs, &req); err != nil {
			writeDetachedError(w, r, err)
			return
		}
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    ownerID,
			Kind:       "sandbox.create",
			TargetName: req.Name,
			Actor:      actor,
			Request:    summarizeCreateRequest(req),
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		created, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			vmOut, execErr := s.executeCreateVM(bgCtx, isAdmin, req)
			s.finishOperation(bgCtx, op, vmOut, execErr)
			if vmOut != nil {
				s.recordEvent("sandbox.created", actor, vmOut.Name, "delivered", 85, map[string]interface{}{
					"vm_id":     vmOut.ID,
					"vcpus":     vmOut.VCPUs,
					"memory_mb": vmOut.MemoryMB,
					"worker_id": vmOut.WorkerID,
					"pool_id":   vmOut.PoolID,
				})
			}
			return vmOut, execErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if created == nil {
			if err != nil {
				writeDetachedError(w, r, err)
				return
			}
			httpError(w, "sandbox creation failed", http.StatusInternalServerError)
			return
		}
		if err != nil {
			// The record exists but auto-start did not complete; surface the
			// reason instead of reporting a plain success.
			var warn *vmStartWarning
			if !errors.As(err, &warn) {
				writeDetachedError(w, r, err)
				return
			}
			w.Header().Set("X-Compute-Boot-Warning", headerSafe(warn.reason))
		}
		w.WriteHeader(http.StatusCreated)
		s.encodeVM(w, created)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleVMActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/sandboxes/")
	path = strings.TrimPrefix(path, "/api/v1/vms/")
	parts := strings.Split(strings.Trim(path, "/"), "/")

	if len(parts) == 0 || parts[0] == "" {
		httpError(w, "missing vm id", http.StatusBadRequest)
		return
	}

	vmID := parts[0]

	v, err := s.resolveAccessibleVM(ctx, r, vmID)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if v == nil {
		httpError(w, "vm not found", http.StatusNotFound)
		return
	}

	// Use the unique internal ID for every downstream manager operation. Names
	// and external IDs can be duplicated by different tenants, and a global
	// lookup would otherwise resolve to another tenant's VM.
	requestedID := vmID
	vmID = vmIdentifier(v)
	displayName := v.Name
	if displayName == "" {
		displayName = requestedID
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			s.encodeVM(w, v)
		case http.MethodDelete:
			if s.rejectIfVMMigrating(w, r, &v) {
				return
			}
			if v.Protected {
				httpError(w, fmt.Sprintf("item %s is protected against deletion", displayName), http.StatusBadRequest)
				return
			}
			_, isAdmin := s.currentOwnerID(r)
			actor := getActor(r)
			op, opErr := s.createOperation(ctx, operationSpec{
				OwnerID:    v.OwnerID,
				Kind:       "sandbox.delete",
				TargetID:   vmIdentifier(v),
				TargetName: displayName,
				Actor:      actor,
				Request:    map[string]interface{}{"id": requestedID},
			})
			if opErr != nil {
				httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
				return
			}
			delErr, disconnected := runDetachedErr(r, func(bgCtx context.Context) error {
				s.startOperation(bgCtx, op)
				s.removePortForwardsForVM(bgCtx, v, true)
				exec, execErr := s.executorForVM(v)
				var err error
				if execErr != nil {
					err = execErr
				} else {
					err = exec.DeleteVM(bgCtx, isAdmin, false, v)
				}
				if err == nil {
					if s.ipamCtrl != nil && v.NetworkID != "" {
						_ = s.ipamCtrl.ReleaseIP(bgCtx, vmIdentifier(v))
						s.syncNetworkDNSToWorkers(bgCtx, v.NetworkID)
					}
					s.recordEvent("sandbox.deleted", actor, requestedID, "delivered", 40, map[string]string{"id": requestedID})
					s.broadcastClusterUpdate()
				}
				s.finishOperation(bgCtx, op, nil, err)
				return err
			})
			if disconnected {
				return
			}
			if delErr != nil {
				if strings.Contains(delErr.Error(), "protected against deletion") {
					httpError(w, fmt.Sprintf("item %s is protected against deletion", displayName), http.StatusBadRequest)
					return
				}
				writeDetachedError(w, r, delErr)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": requestedID})

		case http.MethodPatch, http.MethodPut:
			if s.rejectIfVMMigrating(w, r, &v) {
				return
			}
			var req vm.UpdateVMConfigRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
			actor := getActor(r)
			updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
				u, uErr := s.updateVMConfig(bgCtx, v, req)
				if uErr == nil {
					s.recordEvent("sandbox.config_updated", actor, vmID, "delivered", 20, req)
					s.broadcastClusterUpdate()
				}
				return u, uErr
			})
			if disconnected {
				return
			}
			if err != nil {
				if strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "conflicting") {
					httpError(w, err.Error(), http.StatusBadRequest)
					return
				}
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.encodeVM(w, updated)

		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	action := parts[1]
	if action == "ssh" {
		s.handleVMSSH(w, r, vmID)
		return
	}
	if action == "terminal" {
		s.handleVMTerminal(w, r, vmID)
		return
	}
	if action == "files" {
		s.handleVMFiles(w, r, vmID, parts[2:])
		return
	}
	if action == "processes" || action == "process" {
		s.handleVMProcesses(w, r, vmID, parts[2:])
		return
	}
	if action == "ports" || action == "expose" || action == "unexpose" {
		s.handleVMPorts(w, r, v, action, parts[2:])
		return
	}
	if action == "serve-token" {
		s.handleServeToken(w, r, v)
		return
	}
	if action == "migrate" {
		s.handleVMMigrate(w, r, v)
		return
	}
	if action == "console" {
		s.handleVMConsole(w, r, v)
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "action requires POST", http.StatusMethodNotAllowed)
		return
	}

	switch action {
	case "clone":
		var req vm.CreateRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Name)), "job-") {
			httpError(w, "sandbox name prefix 'job-' is reserved for ephemeral CI jobs", http.StatusBadRequest)
			return
		}
		callerOwner, isAdmin, ok := s.authorizeCreateRequest(w, r, &req)
		if !ok {
			return
		}
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    callerOwner,
			Kind:       "sandbox.clone",
			TargetID:   vmID,
			TargetName: req.Name,
			Actor:      actor,
			Request:    summarizeCreateRequest(req),
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		cloned, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			c, cErr := s.executeCloneVM(bgCtx, isAdmin, vmID, req)
			s.finishOperation(bgCtx, op, c, cErr)
			if c != nil {
				s.recordEvent("sandbox.cloned", actor, c.Name, "delivered", 60, map[string]string{"source_id": vmID, "cloned_id": c.ID})
			}
			return c, cErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if cloned == nil {
			if err != nil {
				writeDetachedError(w, r, err)
				return
			}
			httpError(w, "sandbox clone failed", http.StatusInternalServerError)
			return
		}
		if err != nil {
			var warn *vmStartWarning
			if !errors.As(err, &warn) {
				writeDetachedError(w, r, err)
				return
			}
			w.Header().Set("X-Compute-Boot-Warning", headerSafe(warn.reason))
		}
		w.WriteHeader(http.StatusCreated)
		s.encodeVM(w, cloned)

	case "run", "start":
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		_, isAdmin := s.currentOwnerID(r)
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    v.OwnerID,
			Kind:       "sandbox.start",
			TargetID:   vmID,
			TargetName: displayName,
			Actor:      actor,
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		startedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			if qErr := s.enforceRunQuotaWithAdmin(bgCtx, isAdmin, v); qErr != nil {
				s.finishOperation(bgCtx, op, nil, qErr)
				return nil, &httpStatusError{code: http.StatusTooManyRequests, err: qErr}
			}
			exec, execErr := s.executorForVM(v)
			if execErr != nil {
				s.finishOperation(bgCtx, op, nil, execErr)
				return nil, execErr
			}
			out, uErr := exec.StartVM(bgCtx, v)
			if uErr != nil {
				s.finishOperation(bgCtx, op, nil, uErr)
				return nil, uErr
			}
			if out != nil && out.Status == db.StatusRunning {
				s.schedulePostBootSetup(bgCtx, out)
				if strings.TrimSpace(out.StartupScript) != "" {
					s.schedulePostBootStartupScript(bgCtx, out, out.StartupScript, "")
				}
			}
			s.recordEvent("sandbox.started", actor, vmID, "delivered", 35, nil)
			s.broadcastClusterUpdate()
			s.finishOperation(bgCtx, op, out, nil)
			return out, nil
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.encodeVM(w, startedVM)

	case "restart":
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		_, isAdmin := s.currentOwnerID(r)
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    v.OwnerID,
			Kind:       "sandbox.restart",
			TargetID:   vmID,
			TargetName: displayName,
			Actor:      actor,
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		restartedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			out, rErr := s.restartSingleVM(bgCtx, isAdmin, v, true)
			s.finishOperation(bgCtx, op, out, rErr)
			if rErr == nil {
				s.recordEvent("sandbox.restarted", actor, vmID, "delivered", 40, nil)
			}
			return out, rErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.encodeVM(w, restartedVM)

	case "pause", "save-state", "snapshot":
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    v.OwnerID,
			Kind:       "sandbox.snapshot",
			TargetID:   vmID,
			TargetName: displayName,
			Actor:      actor,
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		savedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			exec, execErr := s.executorForVM(v)
			if execErr != nil {
				s.finishOperation(bgCtx, op, nil, execErr)
				return nil, execErr
			}
			out, sErr := exec.SaveState(bgCtx, v)
			if sErr != nil {
				s.finishOperation(bgCtx, op, nil, sErr)
				return nil, sErr
			}
			s.recordEvent("snapshot.created", actor, vmID, "delivered", 50, nil)
			s.broadcastClusterUpdate()
			s.finishOperation(bgCtx, op, out, nil)
			return out, nil
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.encodeVM(w, savedVM)

	case "resume":
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		if v.Status != db.StatusPaused {
			httpError(w, fmt.Sprintf("sandbox %q cannot be resumed from status %q (must be paused)", displayName, v.Status), http.StatusConflict)
			return
		}
		_, isAdmin := s.currentOwnerID(r)
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    v.OwnerID,
			Kind:       "sandbox.resume",
			TargetID:   vmID,
			TargetName: displayName,
			Actor:      actor,
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		resumedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			if qErr := s.enforceRunQuotaWithAdmin(bgCtx, isAdmin, v); qErr != nil {
				s.finishOperation(bgCtx, op, nil, qErr)
				return nil, &httpStatusError{code: http.StatusTooManyRequests, err: qErr}
			}
			exec, execErr := s.executorForVM(v)
			if execErr != nil {
				s.finishOperation(bgCtx, op, nil, execErr)
				return nil, execErr
			}
			out, uErr := exec.ResumeVM(bgCtx, v)
			if uErr != nil {
				s.finishOperation(bgCtx, op, nil, uErr)
				return nil, uErr
			}
			if out != nil && out.Status == db.StatusRunning {
				s.schedulePostBootSetup(bgCtx, out)
			}
			s.recordEvent("sandbox.resumed", actor, vmID, "delivered", 25, nil)
			s.broadcastClusterUpdate()
			s.finishOperation(bgCtx, op, out, nil)
			return out, nil
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.encodeVM(w, resumedVM)

	case "stop":
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		_, isAdmin := s.currentOwnerID(r)
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    v.OwnerID,
			Kind:       "sandbox.stop",
			TargetID:   vmID,
			TargetName: displayName,
			Actor:      actor,
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		stoppedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			exec, execErr := s.executorForVM(v)
			if execErr != nil {
				s.finishOperation(bgCtx, op, nil, execErr)
				return nil, execErr
			}
			out, sErr := exec.StopVM(bgCtx, isAdmin, v)
			if sErr != nil {
				s.finishOperation(bgCtx, op, nil, sErr)
				return nil, sErr
			}
			if out != nil {
				s.removePortForwardsForVM(bgCtx, out, false)
			}
			s.recordEvent("sandbox.stopped", actor, vmID, "delivered", 30, nil)
			s.broadcastClusterUpdate()
			s.finishOperation(bgCtx, op, out, nil)
			return out, nil
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.encodeVM(w, stoppedVM)

	case "exec":
		var req vm.ExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.User) == "" && !strings.EqualFold(strings.TrimSpace(v.Runtime), "podman") {
			req.User = "compute"
		}
		res, err := s.execOnVM(ctx, v, req, nil)
		if err != nil {
			writeDetachedError(w, r, err)
			return
		}
		s.recordEvent("sandbox.command_executed", getActor(r), vmID, "delivered", 45, map[string]interface{}{"command": req.Command, "exit_code": res.ExitCode})
		json.NewEncoder(w).Encode(res)

	case "exec-stream":
		var req vm.ExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if cur, err := s.getVMRecord(ctx, vmID); err != nil || cur == nil {
			httpError(w, "vm not found", http.StatusNotFound)
			return
		} else {
			v = cur
		}
		if strings.TrimSpace(req.User) == "" && !strings.EqualFold(strings.TrimSpace(v.Runtime), "podman") {
			req.User = "compute"
		}
		if !vm.IsRemoteVM(v) && !s.hasLocalRuntime() {
			httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			httpError(w, "streaming is not supported by this server", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		send := func(ev vm.ExecStreamEvent) error {
			payload, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				return err
			}
			flusher.Flush()
			return nil
		}
		var streamErr error
		if vm.IsRemoteVM(v) {
			streamErr = s.execRemoteVMStream(r.Context(), v, req, send)
		} else if isDriverManagedVM(v) {
			res, execErr := s.execLocalDriverSandbox(r.Context(), v, req, nil)
			if execErr != nil {
				streamErr = execErr
			} else {
				if res.Stdout != "" {
					_ = send(vm.ExecStreamEvent{Stream: "stdout", Data: res.Stdout})
				}
				if res.Stderr != "" {
					_ = send(vm.ExecStreamEvent{Stream: "stderr", Data: res.Stderr})
				}
				code := res.ExitCode
				_ = send(vm.ExecStreamEvent{ExitCode: &code, DurationMs: res.DurationMs})
			}
		} else {
			streamErr = s.vmMgr.ExecVMStream(r.Context(), vmID, req, send)
		}
		if streamErr != nil {
			code := 1
			_ = send(vm.ExecStreamEvent{Error: streamErr.Error(), ExitCode: &code})
		}

	case "public-ip":
		var req vm.UpdateVMConfigRequest
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		q := r.URL.Query()
		if val := q.Get("public_ip"); val != "" {
			b := strings.ToLower(val) == "on" || strings.ToLower(val) == "true" || val == "1"
			req.PublicIP = &b
			req.PublicIPEnabled = &b
		} else if val := q.Get("enabled"); val != "" {
			b := strings.ToLower(val) == "on" || strings.ToLower(val) == "true" || val == "1"
			req.PublicIP = &b
			req.PublicIPEnabled = &b
		}
		updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			u, uErr := s.updateVMConfig(bgCtx, v, req)
			if uErr == nil {
				s.broadcastClusterUpdate()
			}
			return u, uErr
		})
		if disconnected {
			return
		}
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(updated)

	case "network-isolation":
		var req vm.UpdateVMConfigRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		q := r.URL.Query()
		if val := strings.TrimSpace(q.Get("network_isolation")); val != "" {
			req.NetworkIsolation = &val
		} else if val := strings.TrimSpace(q.Get("mode")); val != "" {
			req.NetworkIsolation = &val
		}
		if val := strings.TrimSpace(q.Get("isolated")); val != "" {
			lower := strings.ToLower(val)
			switch lower {
			case "on", "true", "1", "yes", "enabled":
				b := true
				req.Isolated = &b
			case "off", "false", "0", "no", "disabled":
				b := false
				req.Isolated = &b
			default:
				httpError(w, fmt.Sprintf("invalid isolated query parameter %q: expected boolean", val), http.StatusBadRequest)
				return
			}
		}
		if req.NetworkIsolation == nil && req.Isolated == nil {
			httpError(w, "missing network_isolation or isolated parameter", http.StatusBadRequest)
			return
		}
		actor := getActor(r)
		updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			u, uErr := s.updateVMConfig(bgCtx, v, req)
			if uErr == nil {
				s.recordEvent("sandbox.network_isolation_updated", actor, vmID, "delivered", 20, map[string]string{"network_isolation": u.NetworkIsolation})
				s.broadcastClusterUpdate()
			}
			return u, uErr
		})
		if disconnected {
			return
		}
		if err != nil {
			if strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "conflicting") {
				httpError(w, err.Error(), http.StatusBadRequest)
				return
			}
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.encodeVM(w, updated)

	case "config":
		var req vm.UpdateVMConfigRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		actor := getActor(r)
		updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			u, uErr := s.updateVMConfig(bgCtx, v, req)
			if uErr == nil {
				s.recordEvent("sandbox.config_updated", actor, vmID, "delivered", 20, req)
				s.broadcastClusterUpdate()
			}
			return u, uErr
		})
		if disconnected {
			return
		}
		if err != nil {
			if strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "conflicting") {
				httpError(w, err.Error(), http.StatusBadRequest)
				return
			}
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.encodeVM(w, updated)

	case "protect":
		actor := getActor(r)
		updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			t := true
			u, uErr := s.updateVMConfig(bgCtx, v, vm.UpdateVMConfigRequest{Protected: &t})
			if uErr == nil {
				s.recordEvent("sandbox.protected", actor, vmID, "delivered", 20, map[string]bool{"protected": true})
				s.broadcastClusterUpdate()
			}
			return u, uErr
		})
		if disconnected {
			return
		}
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if updated == nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "protected": true})
			return
		}
		s.encodeVM(w, updated)

	case "unprotect":
		actor := getActor(r)
		updated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			f := false
			u, uErr := s.updateVMConfig(bgCtx, v, vm.UpdateVMConfigRequest{Protected: &f})
			if uErr == nil {
				s.recordEvent("sandbox.unprotected", actor, vmID, "delivered", 20, map[string]bool{"protected": false})
				s.broadcastClusterUpdate()
			}
			return u, uErr
		})
		if disconnected {
			return
		}
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if updated == nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "protected": false})
			return
		}
		s.encodeVM(w, updated)

	case "reconcile-ssh", "reconcile":
		syncErr, disconnected := runDetachedErr(r, func(bgCtx context.Context) error {
			exec, err := s.executorForVM(v)
			if err != nil {
				return err
			}
			return exec.SyncSSHKeys(bgCtx, v)
		})
		if disconnected {
			return
		}
		if syncErr != nil {
			httpError(w, "failed to reconcile SSH access: "+syncErr.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "reconciled",
			"sandbox": v.Name,
			"id":      v.ID,
		})

	default:
		httpError(w, "unknown action: "+action, http.StatusBadRequest)
	}
}

func httpError(w http.ResponseWriter, message string, code int) {
	if code != http.StatusRequestEntityTooLarge {
		lowered := strings.ToLower(message)
		if strings.Contains(lowered, "request body too large") || strings.Contains(lowered, "request entity too large") {
			code = http.StatusRequestEntityTooLarge
			message = "request entity too large"
		}
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func readJSON(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			httpError(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return err
		}
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return err
	}
	return nil
}

func writeResourceLimitError(w http.ResponseWriter, _ *http.Request, err error) bool {
	var rle *api.ResourceLimitError
	if !errors.As(err, &rle) || rle == nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(rle)
	return true
}

type ImageListItem struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	BaseImage   string   `json:"base_image,omitempty"`
	Packages    []string `json:"packages,omitempty"`
	SizeMB      int      `json:"size_mb"`
	Status      string   `json:"status"`
	Kind        string   `json:"kind"`
	CreatedAt   string   `json:"created_at,omitempty"`
}

func (s *Server) listImageItems(ctx context.Context, isAdmin bool, canAccess func(ownerID string) bool) ([]ImageListItem, error) {
	if s.getStore() == nil {
		return []ImageListItem{}, nil
	}
	customImgs, err := s.listImageRecords(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ImageListItem, 0, 1+len(customImgs))
	result = append(result, ImageListItem{
		ID:          "img-base-ubuntu-24",
		Name:        "ubuntu-24",
		Description: "Ubuntu 24.04 LTS (Noble Numbat) official MicroVM base image",
		BaseImage:   "ubuntu-24.04",
		Packages:    []string{"openssh-server", "sudo", "curl", "wget", "git", "iputils-ping", "iproute2", "bind9-dnsutils", "netcat-openbsd", "python3", "nodejs", "npm", "jq", "tar", "unzip"},
		SizeMB:      4096,
		Status:      "ready",
		Kind:        "base",
	})
	for _, c := range customImgs {
		if c == nil {
			continue
		}
		if !isAdmin && (canAccess == nil || !canAccess(c.OwnerID)) {
			continue
		}
		createdStr := ""
		if !c.CreatedAt.IsZero() {
			createdStr = c.CreatedAt.Format(time.RFC3339)
		}
		result = append(result, ImageListItem{
			ID:          c.ID,
			Name:        c.Name,
			Description: c.Description,
			BaseImage:   c.BaseImage,
			Packages:    c.Packages,
			SizeMB:      c.SizeMB,
			Status:      string(c.Status),
			Kind:        "custom",
			CreatedAt:   createdStr,
		})
	}
	return result, nil
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, isAdmin := s.currentOwnerID(r)
	switch r.Method {
	case http.MethodGet:
		result, err := s.listImageItems(ctx, isAdmin, func(ownerID string) bool {
			return s.canAccessOwner(r, ownerID)
		})
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(result)

	case http.MethodPost:
		if !s.hasLocalRuntime() {
			httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
			return
		}
		var req vm.BuildImageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := image.ValidateBuildRequest(req); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		ownerID, isAdmin, ok := s.callerIdentity(r)
		if !ok {
			httpError(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if isAdmin {
			if strings.TrimSpace(req.OwnerID) == "" {
				req.OwnerID = ownerID
			}
		} else {
			req.OwnerID = ownerID
		}
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    ownerID,
			Kind:       "image.build",
			TargetName: req.Name,
			Actor:      actor,
			Request: map[string]interface{}{
				"name":       req.Name,
				"base_image": req.BaseImage,
				"packages":   req.Packages,
				"size_mb":    req.SizeMB,
			},
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		img, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.CustomImage, error) {
			s.startOperation(bgCtx, op)
			out, bErr := s.vmMgr.BuildImage(bgCtx, req)
			s.finishOperation(bgCtx, op, out, bErr)
			return out, bErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			if writeResourceLimitError(w, r, err) {
				return
			}
			if strings.Contains(strings.ToLower(err.Error()), "already exists") {
				httpError(w, err.Error(), http.StatusConflict)
				return
			}
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(img)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleImageActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/images/")
	nameOrID := strings.Trim(path, "/")
	if nameOrID == "" {
		httpError(w, "missing image name or id", http.StatusBadRequest)
		return
	}
	if strings.EqualFold(nameOrID, "build") {
		httpError(w, "not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		img, err := s.resolveAccessibleImage(ctx, r, nameOrID)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if img == nil {
			defaultRootfs := s.cfg.Images.DefaultRootfs
			if s.hasLocalRuntime() && s.vmMgr.GetStorageManager() != nil {
				defaultRootfs = s.vmMgr.GetStorageManager().GetConfig().DefaultRootfs
			}
			if defaultRootfs == "" {
				defaultRootfs = config.DefaultRootfsName
			}
			cleanBaseName := strings.TrimSuffix(defaultRootfs, ".ext4")
			if strings.EqualFold(nameOrID, cleanBaseName) ||
				strings.EqualFold(nameOrID, "ubuntu-24") ||
				strings.EqualFold(nameOrID, "ubuntu-24.04") ||
				strings.EqualFold(nameOrID, "ubuntu-2404") ||
				strings.EqualFold(nameOrID, "ubuntu") ||
				strings.EqualFold(nameOrID, "img-base-ubuntu-24") {
				json.NewEncoder(w).Encode(map[string]interface{}{
					"id":          "img-base-ubuntu-24",
					"name":        cleanBaseName,
					"base_image":  "ubuntu-24.04",
					"description": "Ubuntu 24.04 LTS (Noble Numbat) official MicroVM base image",
					"status":      "ready",
					"kind":        "base",
				})
				return
			}
			httpError(w, "image not found", http.StatusNotFound)
			return
		}
		if !s.canAccessOwner(r, img.OwnerID) {
			httpError(w, "image not found", http.StatusNotFound)
			return
		}
		// Custom images are always reported with kind "custom" so CLI and SDK
		// clients can label the image type.
		json.NewEncoder(w).Encode(struct {
			*db.CustomImage
			Kind string `json:"kind"`
		}{CustomImage: img, Kind: "custom"})

	case http.MethodDelete:
		if !s.hasLocalRuntime() {
			httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
			return
		}
		defaultRootfs := s.cfg.Images.DefaultRootfs
		if s.vmMgr.GetStorageManager() != nil {
			defaultRootfs = s.vmMgr.GetStorageManager().GetConfig().DefaultRootfs
		}
		if defaultRootfs == "" {
			defaultRootfs = config.DefaultRootfsName
		}
		cleanBaseName := strings.TrimSuffix(defaultRootfs, ".ext4")
		if strings.EqualFold(nameOrID, cleanBaseName) ||
			strings.EqualFold(nameOrID, "ubuntu-24") ||
			strings.EqualFold(nameOrID, "ubuntu-24.04") ||
			strings.EqualFold(nameOrID, "ubuntu-2404") ||
			strings.EqualFold(nameOrID, "ubuntu") ||
			strings.EqualFold(nameOrID, "img-base-ubuntu-24") {
			httpError(w, "built-in base image cannot be deleted", http.StatusConflict)
			return
		}
		img, err := s.resolveAccessibleImage(ctx, r, nameOrID)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if img == nil || !s.canAccessOwner(r, img.OwnerID) {
			httpError(w, "image not found", http.StatusNotFound)
			return
		}
		// Delete by the unique identifier so a same-named image owned by
		// another tenant is never removed.
		if err := s.vmMgr.DeleteImage(ctx, imageIdentifier(img)); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": nameOrID})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, isAdmin := s.currentOwnerID(r)
	switch r.Method {
	case http.MethodGet:
		tpls, err := s.listTemplateRecords(ctx)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !isAdmin {
			filtered := make([]*db.Template, 0, len(tpls))
			for _, tpl := range tpls {
				if tpl != nil && s.canAccessOwner(r, tpl.OwnerID) {
					filtered = append(filtered, tpl)
				}
			}
			tpls = filtered
		}
		if tpls == nil {
			tpls = []*db.Template{}
		}
		json.NewEncoder(w).Encode(tpls)

	case http.MethodPost:
		if !s.hasLocalRuntime() {
			httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
			return
		}
		var req vm.CreateTemplateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		ownerID, isAdmin, ok := s.callerIdentity(r)
		if !ok {
			httpError(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if isAdmin {
			if strings.TrimSpace(req.OwnerID) == "" {
				req.OwnerID = ownerID
			}
		} else {
			req.OwnerID = ownerID
		}
		if req.VMID != "" {
			src, err := s.resolveAccessibleVM(ctx, r, req.VMID)
			if err != nil || src == nil || !s.canAccessOwner(r, src.OwnerID) {
				httpError(w, "source vm not found", http.StatusNotFound)
				return
			}
			// Pin to the unique internal ID so a same-named VM owned by another
			// tenant can never be snapshotted.
			req.VMID = vmIdentifier(src)
		}
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    ownerID,
			Kind:       "template.create",
			TargetID:   req.VMID,
			TargetName: req.Name,
			Actor:      actor,
			Request:    map[string]interface{}{"name": req.Name, "description": req.Description, "vm_id": req.VMID},
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		tpl, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.Template, error) {
			s.startOperation(bgCtx, op)
			created, cErr := s.vmMgr.CreateTemplate(bgCtx, req)
			s.finishOperation(bgCtx, op, created, cErr)
			return created, cErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			if writeResourceLimitError(w, r, err) {
				return
			}
			if strings.Contains(strings.ToLower(err.Error()), "already exists") {
				httpError(w, err.Error(), http.StatusConflict)
				return
			}
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(tpl)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTemplateActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/templates/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		httpError(w, "missing template name or id", http.StatusBadRequest)
		return
	}

	nameOrID := parts[0]

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			tpl, err := s.resolveAccessibleTemplate(ctx, r, nameOrID)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if tpl == nil || !s.canAccessOwner(r, tpl.OwnerID) {
				httpError(w, "template not found", http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(tpl)

		case http.MethodDelete:
			tpl, err := s.resolveAccessibleTemplate(ctx, r, nameOrID)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if tpl == nil || !s.canAccessOwner(r, tpl.OwnerID) {
				httpError(w, "template not found", http.StatusNotFound)
				return
			}
			if !s.hasLocalRuntime() {
				httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
				return
			}
			// Delete by the unique identifier so a same-named template owned by
			// another tenant is never removed.
			if err := s.vmMgr.DeleteTemplate(ctx, templateIdentifier(tpl)); err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.broadcastClusterUpdate()
			json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": nameOrID})

		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	action := parts[1]
	if action == "launch" {
		if r.Method != http.MethodPost {
			httpError(w, "launch requires POST", http.StatusMethodNotAllowed)
			return
		}
		if !s.hasLocalRuntime() {
			httpError(w, s.errLocalRuntimeUnavailable().Error(), http.StatusNotImplemented)
			return
		}
		tpl, err := s.resolveAccessibleTemplate(ctx, r, nameOrID)
		if err != nil || tpl == nil || !s.canAccessOwner(r, tpl.OwnerID) {
			httpError(w, "template not found", http.StatusNotFound)
			return
		}
		var req vm.CreateRequest
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Name)), "job-") {
			httpError(w, "sandbox name prefix 'job-' is reserved for ephemeral CI jobs", http.StatusBadRequest)
			return
		}
		callerOwner, isAdmin, ok := s.authorizeCreateRequest(w, r, &req)
		if !ok {
			return
		}
		// Apply any template defaults before quota estimation so limits reflect
		// the resources the launched sandbox will actually consume.
		if req.VCPUs <= 0 && tpl.VCPUs > 0 {
			req.VCPUs = tpl.VCPUs
		}
		if req.MemoryMB <= 0 && tpl.MemoryMB > 0 {
			req.MemoryMB = tpl.MemoryMB
		}
		if req.DiskMB <= 0 && tpl.DiskMB > 0 {
			req.DiskMB = tpl.DiskMB
		}
		vcpus, memoryMB, diskMB := s.estimateRequestResources(ctx, req)
		if err := s.enforceCreateQuotaWithAdmin(ctx, isAdmin, req.OwnerID, vcpus, memoryMB, diskMB); err != nil {
			httpError(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		// Templates launch (and run) immediately, so the running quota applies.
		if err := s.enforceRunQuotaWithAdmin(ctx, isAdmin, &db.VM{OwnerID: req.OwnerID, VCPUs: vcpus, MemoryMB: memoryMB, DiskMB: diskMB}); err != nil {
			httpError(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		// Pin to the unique internal ID so duplicate template names cannot
		// resolve to another tenant's template inside the manager.
		tplID := templateIdentifier(tpl)
		actor := getActor(r)
		op, opErr := s.createOperation(ctx, operationSpec{
			OwnerID:    callerOwner,
			Kind:       "sandbox.create",
			TargetID:   tplID,
			TargetName: req.Name,
			Actor:      actor,
			Request:    summarizeCreateRequest(req),
		})
		if opErr != nil {
			httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		launchedVM, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
			s.startOperation(bgCtx, op)
			placeErr := func() error {
				s.createPlaceMu.Lock()
				defer s.createPlaceMu.Unlock()
				workers, localNode, policy, pErr := s.buildPlacementNodes(bgCtx)
				if pErr != nil {
					return nil
				}
				normVCPUs, normMemMB, normDiskMB, normErr := config.ValidateAndNormalizeSpecs(vcpus, memoryMB, diskMB)
				if normErr != nil {
					return normErr
				}
				placeReq := scheduler.SandboxPlacementRequest{
					WorkerID: req.WorkerID,
					PoolID:   req.PoolID,
					VCPUs:    normVCPUs,
					MemoryMB: normMemMB,
					DiskMB:   normDiskMB,
				}
				if localNode != nil {
					// Template launch runs locally on nod_host_local; validate local node fits.
					if _, selErr := scheduler.SelectNodeForSandbox(bgCtx, nil, localNode, placeReq, policy); selErr != nil {
						return selErr
					}
				} else if len(workers) > 0 {
					if _, selErr := scheduler.SelectNodeForSandbox(bgCtx, workers, localNode, placeReq, policy); selErr != nil {
						return selErr
					}
				}
				return nil
			}()
			if placeErr != nil {
				s.finishOperation(bgCtx, op, nil, placeErr)
				return nil, placeErr
			}

			vOut, lErr := s.vmMgr.LaunchTemplate(bgCtx, tplID, req)
			s.finishOperation(bgCtx, op, vOut, lErr)
			if lErr == nil {
				s.broadcastClusterUpdate()
			}
			return vOut, lErr
		})
		if disconnected {
			return
		}
		w.Header().Set("X-Compute-Operation-ID", op.ID)
		if err != nil {
			if writeResourceLimitError(w, r, err) {
				return
			}
			if strings.Contains(strings.ToLower(err.Error()), "already exists") {
				httpError(w, err.Error(), http.StatusConflict)
				return
			}
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(launchedVM)
		return
	}

	httpError(w, "unknown action: "+action, http.StatusBadRequest)
}

type ClusterSnapshot struct {
	Type             string                           `json:"type"`
	Stats            *vm.StatsResult                  `json:"stats,omitempty"`
	VMs              []*db.VM                         `json:"vms"`
	Allocations      []*db.NetworkAllocation          `json:"allocations"`
	NetworkConfig    network.Config                   `json:"network_config"`
	Config           config.GlobalConfig              `json:"config"`
	Queue            map[string]interface{}           `json:"queue"`
	Workers          []*db.WorkerNode                 `json:"workers"`
	Pools            *[]*db.WorkerPool                `json:"pools,omitempty"`
	WorkerTokens     *[]api.WorkerTokenResponse       `json:"worker_tokens,omitempty"`
	NodeInvites      *[]api.NodeInviteResponse        `json:"node_invites,omitempty"`
	Capabilities     *api.ClusterCapabilitiesResponse `json:"capabilities,omitempty"`
	Networks         []api.NetworkResponse            `json:"networks"`
	ProjectEnvs      []api.ProjectEnvRecord           `json:"project_envs"`
	SchedulingPolicy *db.ClusterSchedulingPolicy      `json:"scheduling_policy,omitempty"`
	Resources        *adminResourcesResponse          `json:"resources,omitempty"`
	Templates        []*db.Template                   `json:"templates"`
	Images           []ImageListItem                  `json:"images"`
	PortForwards     []*db.PortForward                `json:"port_forwards"`
	Jobs             []*db.Job                        `json:"jobs"`
	Volumes          []*db.Volume                     `json:"volumes"`
	Events           []*db.AuditEvent                 `json:"events"`
	Timestamp        time.Time                        `json:"timestamp"`
}

func workerTokenMaskID(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "tok_" + hex.EncodeToString(sum[:8])
}

func (s *Server) getClusterSnapshot(ctx context.Context, authCtx *auth.AuthContext) *ClusterSnapshot {
	isAdmin := !s.authEnabled() || isAdminAuthContext(authCtx)
	scoped := s.authEnabled() && !isAdmin

	st := s.getStore()

	var ownerIDList []string
	owners := make(map[string]bool)
	if scoped && authCtx != nil && authCtx.User != nil {
		ownerIDList = append([]string{authCtx.User.ID}, orgIDIfDifferent(authCtx)...)
		for _, oid := range ownerIDList {
			if oid != "" {
				owners[oid] = true
			}
		}
	}

	var stats *vm.StatsResult
	var vms []*db.VM
	if st != nil {
		if scoped {
			if len(ownerIDList) > 0 {
				vms = filterNonJobVMs(s.listVMsForOwners(ctx, ownerIDList))
			}
			stats = snapshotStats(vms, s.resourceLimits())
		} else {
			rawVMs, _ := s.listVMRecords(ctx)
			vms = filterNonJobVMs(rawVMs)
			stats = snapshotStats(vms, s.resourceLimits())
		}
	}
	if vms == nil {
		vms = []*db.VM{}
	}

	allocs := make([]*db.NetworkAllocation, 0)
	if st != nil {
		rawAllocs, _ := st.GetNetworkAllocations(ctx)
		for _, a := range rawAllocs {
			if isJobNetworkAllocation(a) {
				continue
			}
			if scoped && !owners[a.OwnerID] {
				continue
			}
			allocs = append(allocs, a)
		}
	}

	netCfg := s.networkConfig()

	cfg := s.safeConfig(!scoped)

	limits := s.resourceLimits()
	queue := make([]*vm.QueueItem, 0)
	if st != nil {
		rawQueue, _ := s.getQueueItems(ctx)
		for _, q := range rawQueue {
			if isJobQueueItem(q) {
				continue
			}
			if scoped && !owners[q.OwnerID] {
				continue
			}
			queue = append(queue, q)
		}
	}
	queueData := map[string]interface{}{
		"queued_vms":          queue,
		"count":               len(queue),
		"backend_ops_pending": s.backendOpPending(),
		"running_vms":         0,
		"running_vcpus":       0,
		"running_mem_mb":      0,
		"resource_limits":     limits,
	}
	if stats != nil {
		queueData["running_vms"] = stats.RunningVMs
		queueData["running_vcpus"] = stats.RunningVCPUs
		queueData["running_mem_mb"] = stats.RunningMemoryMB
	}

	var workers []*db.WorkerNode
	var poolsPtr *[]*db.WorkerPool
	var tokensPtr *[]api.WorkerTokenResponse
	var policyPtr *db.ClusterSchedulingPolicy
	var resourcesPtr *adminResourcesResponse
	var templatesList []*db.Template
	var imagesList []ImageListItem
	var portForwardsList []*db.PortForward
	var jobsList []*db.Job
	var vols []*db.Volume
	var eventsList []*db.AuditEvent

	if st != nil {
		rawTemplates, _ := s.listTemplateRecords(ctx)
		templatesList = make([]*db.Template, 0, len(rawTemplates))
		for _, tpl := range rawTemplates {
			if tpl == nil {
				continue
			}
			if scoped && !owners[tpl.OwnerID] {
				continue
			}
			templatesList = append(templatesList, tpl)
		}
		if imgs, err := s.listImageItems(ctx, !scoped, func(ownerID string) bool {
			return owners[ownerID]
		}); err == nil {
			imagesList = imgs
		}
	}

	if st != nil {
		if !scoped {
			// Worker topology, pools, tokens, scheduling policy, and host resources are admin-only.
			workers, _ = st.ListWorkerNodes(ctx)
			s.enrichWorkerNodes(workers)

			pools, _ := st.ListWorkerPools(ctx)
			if pools == nil {
				pools = []*db.WorkerPool{}
			}
			poolsPtr = &pools

			rawTokens, _ := st.ListWorkerTokens(ctx)
			maskedTokens := make([]api.WorkerTokenResponse, 0, len(rawTokens))
			for _, t := range rawTokens {
				if t == nil {
					continue
				}
				prefix := t.Token
				if len(prefix) > 8 {
					prefix = prefix[:8]
				}
				expUnix := t.ExpiresAt.Unix()
				maskedTokens = append(maskedTokens, api.WorkerTokenResponse{
					ID:        workerTokenMaskID(t.Token),
					Name:      t.Name,
					Token:     prefix + "…",
					Prefix:    prefix,
					PoolID:    t.PoolID,
					ExpiresAt: &expUnix,
					CreatedAt: t.CreatedAt.Unix(),
				})
			}
			tokensPtr = &maskedTokens

			if pol, err := st.GetSchedulingPolicy(ctx); err == nil {
				policyPtr = &pol
			} else {
				defPol := db.DefaultSchedulingPolicy()
				policyPtr = &defPol
			}

			resourcesPtr = s.getCachedAdminResources(ctx)
		}
		if scoped {
			if len(ownerIDList) > 0 {
				jobsList = s.listJobsForOwners(ctx, ownerIDList)
				vols = filterNonJobVolumes(s.listVolumesForOwners(ctx, ownerIDList))
				seenPF := make(map[string]bool)
				for _, oid := range ownerIDList {
					if owned, err := st.ListPortForwardsByOwner(ctx, oid); err == nil {
						for _, pf := range owned {
							if pf == nil || seenPF[pf.ID] {
								continue
							}
							seenPF[pf.ID] = true
							portForwardsList = append(portForwardsList, pf)
						}
					}
				}
			}
			if authCtx != nil && authCtx.User != nil {
				allEvents, _ := st.ListAuditEvents(ctx, 100)
				for _, evt := range allEvents {
					if evt != nil && evt.Actor == authCtx.User.Username {
						eventsList = append(eventsList, evt)
						if len(eventsList) >= 50 {
							break
						}
					}
				}
			}
		} else {
			jobsList, _ = st.ListJobs(ctx, "")
			rawVols, _ := st.ListVolumes(ctx)
			vols = filterNonJobVolumes(rawVols)
			portForwardsList, _ = st.ListPortForwards(ctx)
			eventsList, _ = st.ListAuditEvents(ctx, 50)
		}
	}
	if workers == nil {
		workers = []*db.WorkerNode{}
	}
	if templatesList == nil {
		templatesList = []*db.Template{}
	}
	if imagesList == nil {
		imagesList = []ImageListItem{}
	}
	if portForwardsList == nil {
		portForwardsList = []*db.PortForward{}
	}
	if jobsList == nil {
		jobsList = []*db.Job{}
	}
	if vols == nil {
		vols = []*db.Volume{}
	}
	if eventsList == nil {
		eventsList = []*db.AuditEvent{}
	}

	caps := s.buildClusterCapabilities(ctx)
	networksList := make([]api.NetworkResponse, 0)
	if s.ipamCtrl != nil {
		listOwner := ""
		if scoped && authCtx != nil && authCtx.User != nil {
			listOwner = authCtx.User.ID
		}
		if nets, err := s.ipamCtrl.ListNetworks(ctx, listOwner); err == nil {
			for _, n := range nets {
				if n == nil {
					continue
				}
				allocs, _ := s.ipamCtrl.ListAllocations(ctx, n.ID)
				networksList = append(networksList, networkToAPIResponse(n, len(allocs)))
			}
		}
	}
	var nodeInvitesPtr *[]api.NodeInviteResponse
	if isAdmin && st != nil {
		if invites, err := st.ListNodeInvites(ctx); err == nil {
			invList := make([]api.NodeInviteResponse, 0, len(invites))
			for _, inv := range invites {
				if inv == nil {
					continue
				}
				invList = append(invList, nodeInviteToResponse(inv))
			}
			nodeInvitesPtr = &invList
		}
	}

	projectEnvsList := make([]api.ProjectEnvRecord, 0)
	if st != nil {
		listOwner := ""
		if scoped && authCtx != nil && authCtx.User != nil {
			listOwner = authCtx.User.ID
		}
		if pEnvs, err := st.ListProjectEnvironments(ctx, listOwner); err == nil {
			for _, pe := range pEnvs {
				if pe == nil {
					continue
				}
				projectEnvsList = append(projectEnvsList, projectEnvToAPI(pe))
			}
		}
	}

	return &ClusterSnapshot{
		Type:             "snapshot",
		Stats:            stats,
		VMs:              vms,
		Allocations:      allocs,
		NetworkConfig:    netCfg,
		Config:           cfg,
		Queue:            queueData,
		Workers:          workers,
		Pools:            poolsPtr,
		WorkerTokens:     tokensPtr,
		NodeInvites:      nodeInvitesPtr,
		Capabilities:     &caps,
		Networks:         networksList,
		ProjectEnvs:      projectEnvsList,
		SchedulingPolicy: policyPtr,
		Resources:        resourcesPtr,
		Templates:        templatesList,
		Images:           imagesList,
		PortForwards:     portForwardsList,
		Jobs:             jobsList,
		Volumes:          vols,
		Events:           eventsList,
		Timestamp:        time.Now().UTC(),
	}
}

func orgIDIfDifferent(authCtx *auth.AuthContext) []string {
	if authCtx == nil || authCtx.OrgID == "" || authCtx.User == nil || authCtx.OrgID == authCtx.User.ID {
		return nil
	}
	return []string{authCtx.OrgID}
}

func snapshotStats(vms []*db.VM, limits config.ResourceLimits) *vm.StatsResult {
	stats := &vm.StatsResult{ResourceLimits: &limits}
	for _, v := range vms {
		if v == nil {
			continue
		}
		stats.TotalVMs++
		stats.TotalVCPUs += v.VCPUs
		stats.TotalMemoryMB += v.MemoryMB
		switch v.Status {
		case db.StatusRunning:
			stats.RunningVMs++
			stats.RunningVCPUs += v.VCPUs
			stats.RunningMemoryMB += v.MemoryMB
		case db.StatusQueued:
			stats.QueuedVMs++
		case db.StatusStopped:
			stats.StoppedVMs++
		case db.StatusCreated:
			stats.CreatedVMs++
		case db.StatusPaused:
			stats.SnapshottedVMs++
		}
	}
	return stats
}

type wsClient struct {
	authCtx  *auth.AuthContext
	notifyCh chan struct{}
	eventCh  chan []byte
}

func (s *Server) registerWSClient(c *wsClient) {
	s.wsMu.Lock()
	if s.wsClients == nil {
		s.wsClients = make(map[*wsClient]struct{})
	}
	s.wsClients[c] = struct{}{}
	s.wsMu.Unlock()
}

func (s *Server) unregisterWSClient(c *wsClient) {
	s.wsMu.Lock()
	delete(s.wsClients, c)
	s.wsMu.Unlock()
}

// broadcastClusterUpdate wakes all connected WebSocket clients so they emit a
// fresh RBAC-scoped snapshot immediately after cluster state changes.
func (s *Server) broadcastClusterUpdate() {
	s.wsMu.RLock()
	for c := range s.wsClients {
		select {
		case c.notifyCh <- struct{}{}:
		default:
		}
	}
	s.wsMu.RUnlock()
}

func (s *Server) isAllowedWSOrigin(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	originHost := strings.ToLower(u.Host)
	// Check configured PublicURL
	if pub := s.cfg.Server.NormalizedPublicURL(); pub != "" {
		if parsed, err := url.Parse(pub); err == nil && parsed.Host != "" {
			if strings.EqualFold(originHost, parsed.Host) {
				return true
			}
		}
	}
	// Check ServeDomain
	if d := s.cfg.ServeDomainResolved(); d != "" {
		if strings.EqualFold(originHost, d) || strings.HasSuffix(originHost, "."+strings.ToLower(d)) {
			return true
		}
	}
	// Check Network BaseDomain
	if bd := s.cfg.Network.BaseDomain; bd != "" {
		if strings.EqualFold(originHost, bd) || strings.HasSuffix(originHost, "."+strings.ToLower(bd)) {
			return true
		}
	}
	return false
}

func (s *Server) checkWebSocketOrigin(w http.ResponseWriter, r *http.Request) (*websocket.AcceptOptions, bool) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Non-browser CLI, worker agent, SDK: allow.
		return &websocket.AcceptOptions{}, true
	}

	originURL, err := url.Parse(origin)
	if err != nil || originURL.Host == "" {
		httpError(w, "forbidden: invalid origin", http.StatusForbidden)
		return nil, false
	}

	host := r.Host
	if s.rateLimiter != nil && s.rateLimiter.IsTrustedProxy(r.RemoteAddr) {
		if xfh := r.Header.Get("X-Forwarded-Host"); xfh != "" {
			parts := strings.Split(xfh, ",")
			host = strings.TrimSpace(parts[0])
		}
	}

	allowed := false
	if strings.EqualFold(originURL.Host, host) {
		allowed = true
	} else if s.isAllowedWSOrigin(originURL) {
		allowed = true
	}

	if !allowed {
		httpError(w, "forbidden: cross-origin websocket upgrade rejected", http.StatusForbidden)
		return nil, false
	}

	return &websocket.AcceptOptions{
		OriginPatterns: []string{strings.ToLower(originURL.Host)},
	}, true
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	opts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		return
	}
	conn, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	defer conn.Close(websocket.StatusInternalError, "server closed")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	authCtx := auth.GetAuth(r.Context())
	client := &wsClient{
		authCtx:  authCtx,
		notifyCh: make(chan struct{}, 1),
		eventCh:  make(chan []byte, 16),
	}
	s.registerWSClient(client)
	defer s.unregisterWSClient(client)

	writeSnapshot := func() error {
		snap := s.getClusterSnapshot(ctx, authCtx)
		data, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		return conn.Write(ctx, websocket.MessageText, data)
	}

	// Initial snapshot written synchronously before starting reader goroutine.
	if err := writeSnapshot(); err != nil {
		return
	}

	// Incoming message loop: never writes directly to conn; signals notifyCh so
	// all WebSocket writes stay serialized on this single writer goroutine.
	go func() {
		defer cancel()
		for {
			msgType, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if msgType == websocket.MessageText {
				var req map[string]interface{}
				_ = json.Unmarshal(data, &req)
				select {
				case client.notifyCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	ticker := time.NewTicker(2000 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		case evtFrame := <-client.eventCh:
			if err := conn.Write(ctx, websocket.MessageText, evtFrame); err != nil {
				return
			}
		case <-client.notifyCh:
			if err := writeSnapshot(); err != nil {
				return
			}
		case <-ticker.C:
			if err := writeSnapshot(); err != nil {
				return
			}
		}
	}
}

type CreateKeyRequest struct {
	Name         string `json:"name"`
	PublicKey    string `json:"public_key"`
	AllSandboxes bool   `json:"all_sandboxes"`
	// IsDefault makes the new key the owner's default: it is embedded into
	// every new sandbox unless the creation request chooses otherwise. When
	// omitted, the first key on an account becomes the default automatically.
	IsDefault bool `json:"is_default,omitempty"`
}

type UpdateKeyRequest struct {
	Name         *string `json:"name"`
	PublicKey    *string `json:"public_key"`
	AllSandboxes *bool   `json:"all_sandboxes"`
	IsDefault    *bool   `json:"is_default"`
}

// syncAccountSSHKeys reconciles account-wide keys for a key's owner. It never
// fails the key operation: per-sandbox failures are reported in the response
// payload and logged.
func (s *Server) syncAccountSSHKeys(ctx context.Context, key *db.SSHKey) *vm.SSHKeySyncResult {
	if key == nil || s.getStore() == nil {
		return nil
	}
	result := &vm.SSHKeySyncResult{}
	if s.hasLocalRuntime() {
		localRes, err := s.vmMgr.SyncSSHKeysForOwner(ctx, key.OwnerID)
		if err != nil {
			log.Printf("[ssh-keys] reconcile owner %s: %v", key.OwnerID, err)
			result.Failed = append(result.Failed, vm.SSHKeySyncFailure{Error: err.Error()})
		} else if localRes != nil {
			result.Applied = append(result.Applied, localRes.Applied...)
			result.Failed = append(result.Failed, localRes.Failed...)
		}
	}
	if remoteRes := s.syncRemoteSSHKeysForOwner(ctx, key.OwnerID); remoteRes != nil {
		result.Applied = append(result.Applied, remoteRes.Applied...)
		result.Failed = append(result.Failed, remoteRes.Failed...)
	}
	if len(result.Failed) > 0 {
		log.Printf("[ssh-keys] reconcile owner %s: %d applied, %d failed", key.OwnerID, len(result.Applied), len(result.Failed))
	}
	return result
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	ownerID, isAdmin, ok := s.callerIdentity(r)
	if !ok {
		httpError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		var keys []*db.SSHKey
		var err error
		if isAdmin {
			keys, err = s.getStore().ListSSHKeys(r.Context(), "")
		} else {
			seen := make(map[string]bool)
			for _, oid := range s.ownerIDsFor(r) {
				owned, listErr := s.getStore().ListSSHKeys(r.Context(), oid)
				if listErr != nil {
					err = listErr
					break
				}
				for _, k := range owned {
					if k == nil || seen[k.ID] {
						continue
					}
					seen[k.ID] = true
					keys = append(keys, k)
				}
			}
		}
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to list keys: %v"}`, err), http.StatusInternalServerError)
			return
		}
		if keys == nil {
			keys = []*db.SSHKey{}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"keys": keys})

	case http.MethodPost:
		var req CreateKeyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.PublicKey = strings.TrimSpace(req.PublicKey)
		if req.Name == "" || req.PublicKey == "" {
			http.Error(w, `{"error":"name and public_key are required"}`, http.StatusBadRequest)
			return
		}

		parsedKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(req.PublicKey))
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"invalid public key format: %v"}`, err), http.StatusBadRequest)
			return
		}

		fingerprint := ssh.FingerprintSHA256(parsedKey)
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		keyID := fmt.Sprintf("ssh_%s", hex.EncodeToString(b))

		// Enforce unique SSH key names per account and make the first key default.
		existing, err := s.getStore().ListSSHKeys(r.Context(), ownerID)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to list keys: %v"}`, err), http.StatusInternalServerError)
			return
		}
		for _, k := range existing {
			if k != nil && strings.EqualFold(strings.TrimSpace(k.Name), req.Name) {
				httpError(w, fmt.Sprintf("SSH key with name %q already exists", req.Name), http.StatusConflict)
				return
			}
		}
		isDefault := req.IsDefault
		if !isDefault {
			isDefault = len(existing) == 0
		}

		key := &db.SSHKey{
			ID:           keyID,
			OwnerID:      ownerID,
			Name:         req.Name,
			PublicKey:    req.PublicKey,
			Fingerprint:  fingerprint,
			AllSandboxes: req.AllSandboxes,
			IsDefault:    isDefault,
			CreatedAt:    time.Now().UTC(),
		}

		if err := s.getStore().SaveSSHKey(r.Context(), key); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to save key: %v"}`, err), http.StatusInternalServerError)
			return
		}
		if key.IsDefault {
			if err := s.getStore().SetDefaultSSHKey(r.Context(), key.OwnerID, key.ID); err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"failed to set default key: %v"}`, err), http.StatusInternalServerError)
				return
			}
		}

		if key.AllSandboxes {
			s.syncAccountSSHKeys(r.Context(), key)
		}
		s.recordEvent("ssh_key.created", getActor(r), key.Name, "delivered", 15, map[string]interface{}{
			"name":          key.Name,
			"fingerprint":   key.Fingerprint,
			"all_sandboxes": key.AllSandboxes,
			"is_default":    key.IsDefault,
		})
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(key)

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleKeyActions(w http.ResponseWriter, r *http.Request) {
	rest := r.URL.Path
	switch {
	case strings.HasPrefix(rest, "/api/v1/ssh-keys/"):
		rest = strings.TrimPrefix(rest, "/api/v1/ssh-keys/")
	default:
		rest = strings.TrimPrefix(rest, "/api/v1/keys/")
	}
	rest = strings.Trim(rest, "/")
	parts := strings.Split(rest, "/")
	idOrName := ""
	if len(parts) > 0 {
		idOrName = strings.TrimSpace(parts[0])
	}
	action := ""
	if len(parts) > 1 {
		action = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	if idOrName == "" {
		http.Error(w, `{"error":"key id or name required"}`, http.StatusBadRequest)
		return
	}

	if idOrName == "reconcile" {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		ownerID, _, _ := s.callerIdentity(r)
		res := &vm.SSHKeySyncResult{}
		if s.hasLocalRuntime() {
			localRes, err := s.vmMgr.SyncSSHKeysForOwner(r.Context(), ownerID)
			if err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"reconciliation failed: %v"}`, err), http.StatusInternalServerError)
				return
			}
			if localRes != nil {
				res.Applied = append(res.Applied, localRes.Applied...)
				res.Failed = append(res.Failed, localRes.Failed...)
			}
		}
		if remoteRes := s.syncRemoteSSHKeysForOwner(r.Context(), ownerID); remoteRes != nil {
			res.Applied = append(res.Applied, remoteRes.Applied...)
			res.Failed = append(res.Failed, remoteRes.Failed...)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "reconciled", "sync": res})
		return
	}

	key, err := s.resolveAccessibleSSHKey(r.Context(), r, idOrName)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to get key: %v"}`, err), http.StatusInternalServerError)
		return
	}
	if key == nil {
		http.Error(w, fmt.Sprintf(`{"error":"key not found: %s"}`, idOrName), http.StatusNotFound)
		return
	}

	if action != "" {
		if action != "apply" {
			http.Error(w, `{"error":"unknown key action"}`, http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		key.AllSandboxes = true
		if err := s.getStore().SaveSSHKey(r.Context(), key); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to save key: %v"}`, err), http.StatusInternalServerError)
			return
		}
		sync := s.syncAccountSSHKeys(r.Context(), key)
		s.recordEvent("ssh_key.applied", getActor(r), key.Name, "delivered", 25, map[string]interface{}{
			"id": key.ID, "name": key.Name, "all_sandboxes": true,
		})
		json.NewEncoder(w).Encode(map[string]interface{}{"key": key, "sync": sync})
		return
	}

	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(key)

	case http.MethodPatch, http.MethodPut:
		var req UpdateKeyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
			return
		}
		oldKey := key.PublicKey
		if req.Name != nil {
			name := strings.TrimSpace(*req.Name)
			if name == "" {
				http.Error(w, `{"error":"name cannot be empty"}`, http.StatusBadRequest)
				return
			}
			key.Name = name
		}
		keyChanged := false
		if req.PublicKey != nil {
			pub := strings.TrimSpace(*req.PublicKey)
			if pub == "" {
				http.Error(w, `{"error":"public_key cannot be empty"}`, http.StatusBadRequest)
				return
			}
			parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pub))
			if err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"invalid public key format: %v"}`, err), http.StatusBadRequest)
				return
			}
			if pub != key.PublicKey {
				keyChanged = true
			}
			key.PublicKey = pub
			key.Fingerprint = ssh.FingerprintSHA256(parsed)
		}
		if req.AllSandboxes != nil {
			key.AllSandboxes = *req.AllSandboxes
		}
		if req.IsDefault != nil {
			key.IsDefault = *req.IsDefault
		}
		if err := s.getStore().SaveSSHKey(r.Context(), key); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to save key: %v"}`, err), http.StatusInternalServerError)
			return
		}
		if req.IsDefault != nil && *req.IsDefault {
			// Clear the flag from the owner's other keys; SaveSSHKey above
			// already persisted is_default for this row.
			if err := s.getStore().SetDefaultSSHKey(r.Context(), key.OwnerID, key.ID); err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"failed to set default key: %v"}`, err), http.StatusInternalServerError)
				return
			}
		}

		// Keep existing sandboxes in sync: update per-sandbox references when the
		// key material changed, then reconcile the owner's managed key set.
		if keyChanged && !key.AllSandboxes {
			if affected, err := s.replaceSandboxSSHKey(r.Context(), key.OwnerID, oldKey, key.PublicKey); err != nil {
				log.Printf("[ssh-keys] update sandbox references for %s: %v", key.ID, err)
			} else {
				for _, vmID := range affected {
					if v, _ := s.getStore().GetVM(r.Context(), vmID); vm.IsRemoteVM(v) {
						if err := s.syncRemoteVMSSHKeys(r.Context(), v); err != nil {
							log.Printf("[ssh-keys] remote sync %s after key update: %v", vmID, err)
						}
					} else if s.hasLocalRuntime() {
						if err := s.vmMgr.SyncSSHKeysForVM(r.Context(), vmID); err != nil {
							log.Printf("[ssh-keys] sync %s after key update: %v", vmID, err)
						}
					}
				}
			}
		}
		if keyChanged || (req.AllSandboxes != nil) {
			s.syncAccountSSHKeys(r.Context(), key)
		}
		s.recordEvent("ssh_key.updated", getActor(r), key.Name, "delivered", 15, map[string]interface{}{
			"id": key.ID, "name": key.Name, "all_sandboxes": key.AllSandboxes, "is_default": key.IsDefault,
		})
		json.NewEncoder(w).Encode(key)

	case http.MethodDelete:
		if err := s.getStore().DeleteSSHKey(r.Context(), key.ID); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to delete key: %v"}`, err), http.StatusInternalServerError)
			return
		}
		// Removing an account-wide key also removes it from existing sandboxes.
		if key.AllSandboxes {
			s.syncAccountSSHKeys(r.Context(), key)
		}
		s.recordEvent("ssh_key.deleted", getActor(r), key.Name, "delivered", 15, map[string]interface{}{"id": key.ID, "name": key.Name})
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": key.ID})

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// authorizedKeyFromSigner returns the authorized_keys line for signer, reading
// privPath+".pub" when available and otherwise deriving it from the private
// signer (and best-effort persisting the .pub sidecar).
func authorizedKeyFromSigner(privPath string, signer ssh.Signer) string {
	if pubData, err := os.ReadFile(privPath + ".pub"); err == nil {
		if trimmed := strings.TrimSpace(string(pubData)); trimmed != "" {
			return string(pubData)
		}
	}
	if signer == nil {
		return ""
	}
	pubLine := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	if privPath != "" && pubLine != "" {
		_ = os.WriteFile(privPath+".pub", []byte(pubLine), 0644)
	}
	return pubLine
}

// EnsureHostSSHKey auto-generates or loads the master host Ed25519 SSH key.
func (s *Server) EnsureHostSSHKey() (ssh.Signer, string, error) {
	explicitPath := strings.TrimSpace(s.cfg.Images.SSHKeyPath)
	defaultSSHKey := filepath.Join(config.DefaultDataDir(), "images", "ssh", "id_ed25519")
	if explicitPath != "" && explicitPath != "/var/lib/compute/images/ssh/id_ed25519" && explicitPath != defaultSSHKey {
		if data, err := os.ReadFile(explicitPath); err == nil {
			if signer, err := ssh.ParsePrivateKey(data); err == nil {
				return signer, authorizedKeyFromSigner(explicitPath, signer), nil
			}
		} else if os.IsNotExist(err) {
			if signer, pubBytes, genErr := generateHostEd25519(explicitPath); genErr == nil {
				return signer, string(pubBytes), nil
			}
		}
	}

	var candidates []string
	if s.cfg.IsMasterOnly() && s.cfg.Server.DBPath != "" {
		masterKeyPath := filepath.Join(filepath.Dir(s.cfg.Server.DBPath), "ssh", "id_ed25519")
		if data, err := os.ReadFile(masterKeyPath); err == nil {
			if signer, err := ssh.ParsePrivateKey(data); err == nil {
				return signer, authorizedKeyFromSigner(masterKeyPath, signer), nil
			}
		} else if os.IsNotExist(err) {
			if signer, pubBytes, genErr := generateHostEd25519(masterKeyPath); genErr == nil {
				return signer, string(pubBytes), nil
			}
		}
		candidates = append(candidates, masterKeyPath)
	}
	if s.cfg.Images.SSHKeyPath != "" {
		candidates = append(candidates, s.cfg.Images.SSHKeyPath)
	}
	if s.cfg.Images.ImagesDir != "" {
		candidates = append(candidates, filepath.Join(s.cfg.Images.ImagesDir, "ssh", "id_ed25519"))
	}
	candidates = append(candidates, "/var/lib/compute/images/ssh/id_ed25519")
	if !s.cfg.IsMasterOnly() && s.cfg.Server.DBPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(s.cfg.Server.DBPath), "ssh", "id_ed25519"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".ssh", "id_ed25519"))
	}

	// 1. Check if an existing key is already present
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if data, err := os.ReadFile(cand); err == nil {
			signer, err := ssh.ParsePrivateKey(data)
			if err == nil {
				return signer, authorizedKeyFromSigner(cand, signer), nil
			}
		}
	}

	// 2. Fallback to temporary directory if system directories are not writable
	candidates = append(candidates, filepath.Join(os.TempDir(), "compute-ssh", "id_ed25519"))

	var genErr error
	for _, targetPath := range candidates {
		if targetPath == "" {
			continue
		}
		signer, pubBytes, err := generateHostEd25519(targetPath)
		if err == nil {
			return signer, string(pubBytes), nil
		}
		genErr = err
	}

	return nil, "", fmt.Errorf("failed to auto-generate master host ssh key: %w", genErr)
}

func generateHostEd25519(privPath string) (ssh.Signer, []byte, error) {
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	block, err := ssh.MarshalPrivateKey(privKey, "compute-host-master-key")
	if err != nil {
		return nil, nil, err
	}
	privPEM := pem.EncodeToMemory(block)

	sshPubKey, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return nil, nil, err
	}
	pubBytes := ssh.MarshalAuthorizedKey(sshPubKey)

	if err := os.MkdirAll(filepath.Dir(privPath), 0700); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(privPath, privPEM, 0600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(privPath+".pub", pubBytes, 0644); err != nil {
		return nil, nil, err
	}

	signer, err := ssh.ParsePrivateKey(privPEM)
	if err != nil {
		return nil, nil, err
	}

	return signer, pubBytes, nil
}

func (s *Server) resolveSSHKey(keyPath, pubKey, keyName string) []ssh.AuthMethod {
	var signers []ssh.Signer
	seenFP := make(map[string]bool)
	addSigner := func(signer ssh.Signer) {
		if signer == nil {
			return
		}
		fp := ssh.FingerprintSHA256(signer.PublicKey())
		if seenFP[fp] {
			return
		}
		seenFP[fp] = true
		signers = append(signers, signer)
	}

	seenPath := make(map[string]bool)
	addPath := func(cand string) {
		if cand == "" || seenPath[cand] {
			return
		}
		seenPath[cand] = true
		data, err := os.ReadFile(cand)
		if err != nil {
			return
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			return
		}
		addSigner(signer)
	}

	// Prioritize explicit keyPath first, then always include the control-plane
	// host key before falling back to generic host/user keys.
	if keyPath != "" {
		addPath(keyPath)
	}
	if signer, _, err := s.EnsureHostSSHKey(); err == nil && signer != nil {
		addSigner(signer)
	}

	candidates := []string{}
	if s.cfg.IsMasterOnly() && s.cfg.Server.DBPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(s.cfg.Server.DBPath), "ssh", "id_ed25519"))
	}
	if s.cfg.Images.SSHKeyPath != "" {
		candidates = append(candidates, s.cfg.Images.SSHKeyPath)
	}
	if s.cfg.Images.ImagesDir != "" {
		candidates = append(candidates, filepath.Join(s.cfg.Images.ImagesDir, "ssh", "id_ed25519"))
	}
	candidates = append(candidates, "/var/lib/compute/images/ssh/id_ed25519")
	if !s.cfg.IsMasterOnly() && s.cfg.Server.DBPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(s.cfg.Server.DBPath), "ssh", "id_ed25519"))
	}
	candidates = append(candidates, filepath.Join(os.TempDir(), "compute-ssh", "id_ed25519"))

	if home, err := os.UserHomeDir(); err == nil {
		sshDir := filepath.Join(home, ".ssh")
		if keyName != "" {
			for _, ext := range []string{"", ".pem", ".id"} {
				candidates = append(candidates, filepath.Join(sshDir, keyName+ext))
			}
		}
		for _, name := range []string{"id_ed25519", "prox", "id_rsa", "id_ecdsa"} {
			candidates = append(candidates, filepath.Join(sshDir, name))
		}
	}

	for _, cand := range candidates {
		addPath(cand)
	}

	if len(signers) == 0 {
		return nil
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signers...)}
}

func resolveVMSSHAddr(v *db.VM, defaultPort string) string {
	if defaultPort == "" {
		defaultPort = "22"
	}
	if v == nil {
		return ""
	}
	if host, port, err := net.SplitHostPort(v.IPAddress); err == nil && host != "" && port != "" {
		return net.JoinHostPort(host, port)
	}
	return net.JoinHostPort(v.IPAddress, defaultPort)
}

func (s *Server) handleSSHDirect(w http.ResponseWriter, r *http.Request) {
	vmID := strings.TrimPrefix(r.URL.Path, "/api/v1/ssh/")
	vmID = strings.Trim(vmID, "/")
	if vmID == "" {
		httpError(w, "missing vm id", http.StatusBadRequest)
		return
	}
	s.handleVMSSH(w, r, vmID)
}

func (s *Server) handleVMSSH(w http.ResponseWriter, r *http.Request, vmID string) {
	// 1. Scoped API key enforcement: must possess ssh:vms, *, or admin
	if s.authEnabled() {
		authCtx := auth.GetAuth(r.Context())
		if authCtx != nil && authCtx.AuthType == "api_key" {
			if !s.scopePermits(authCtx, "ssh", "vms") {
				s.recordEvent("ssh.tunnel_attempt", getActor(r), vmID, "rejected", 0, map[string]interface{}{
					"reason": "insufficient_scope",
					"error":  "ssh:vms scope required",
				})
				httpError(w, "forbidden: insufficient scope for ssh:vms", http.StatusForbidden)
				return
			}
		}
	}

	v, err := s.resolveAccessibleVM(r.Context(), r, vmID)
	isWS := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	if err != nil || v == nil {
		s.recordEvent("ssh.tunnel_attempt", getActor(r), vmID, "rejected", 0, map[string]interface{}{
			"reason": "vm_not_found",
		})
		if isWS {
			opts, ok := s.checkWebSocketOrigin(w, r)
			if !ok {
				return
			}
			if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM not found: "+vmID+"\r\n"))
				_ = conn.Close(websocket.StatusNormalClosure, "vm not found")
			}
		} else {
			httpError(w, "vm not found", http.StatusNotFound)
		}
		return
	}

	if !s.canAccessOwner(r, v.OwnerID) {
		s.recordEvent("ssh.tunnel_attempt", getActor(r), vmID, "rejected", 0, map[string]interface{}{
			"reason": "forbidden_cross_tenant",
		})
		if isWS {
			opts, ok := s.checkWebSocketOrigin(w, r)
			if !ok {
				return
			}
			if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM not found: "+vmID+"\r\n"))
				_ = conn.Close(websocket.StatusNormalClosure, "vm not found")
			}
		} else {
			httpError(w, "vm not found", http.StatusNotFound)
		}
		return
	}

	if v.Status == db.StatusPaused {
		exec, execErr := s.executorForVM(v)
		if execErr != nil {
			if isWS {
				opts, ok := s.checkWebSocketOrigin(w, r)
				if !ok {
					return
				}
				if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
					msg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m Failed to wake paused VM '%s': %v\r\n", v.Name, execErr)
					_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
					_ = conn.Close(websocket.StatusInternalError, "resume failed")
				}
			} else {
				httpError(w, fmt.Sprintf("failed to wake paused vm %s: %v", vmID, execErr), http.StatusInternalServerError)
			}
			return
		}
		out, uErr := exec.ResumeVM(r.Context(), v)
		if uErr != nil {
			if isWS {
				opts, ok := s.checkWebSocketOrigin(w, r)
				if !ok {
					return
				}
				if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
					msg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m Failed to wake paused VM '%s': %v\r\n", v.Name, uErr)
					_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
					_ = conn.Close(websocket.StatusInternalError, "resume failed")
				}
			} else {
				httpError(w, fmt.Sprintf("failed to wake paused vm %s: %v", vmID, uErr), http.StatusInternalServerError)
			}
			return
		}
		if out != nil {
			v = out
			if v.Status == db.StatusRunning {
				s.schedulePostBootSetup(r.Context(), v)
			}
		}
		s.recordEvent("sandbox.resumed", getActor(r), vmID, "delivered", 25, map[string]interface{}{
			"reason": "ssh_wake",
		})
		s.broadcastClusterUpdate()
	}

	if !v.Status.IsActiveRunning() {
		if isWS {
			opts, ok := s.checkWebSocketOrigin(w, r)
			if !ok {
				return
			}
			if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
				msg := fmt.Sprintf("\r\n\x1b[33;1m[Compute Notice]\x1b[0m VM '%s' is currently %s.\r\nPlease start the instance to open an SSH session.\r\n", v.Name, v.Status)
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
				_ = conn.Close(websocket.StatusNormalClosure, "vm not running")
			}
		} else {
			httpError(w, fmt.Sprintf("vm %s is not running (status: %s)", vmID, v.Status), http.StatusBadRequest)
		}
		return
	}

	isRawStream := r.URL.Query().Get("stream") == "raw" || r.URL.Query().Get("mode") == "stdio"
	forceSSH := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force_ssh")), "true") ||
		strings.TrimSpace(r.URL.Query().Get("force_ssh")) == "1"
	usePodmanAttach := strings.EqualFold(strings.TrimSpace(v.Runtime), "podman") && !forceSSH && !isRawStream && !vm.IsRemoteVM(v) && s.sandboxSvc != nil

	if v.IPAddress == "" && !usePodmanAttach {
		if isWS {
			opts, ok := s.checkWebSocketOrigin(w, r)
			if !ok {
				return
			}
			if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
				msg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM '%s' has no allocated IP address.\r\n", v.Name)
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
				_ = conn.Close(websocket.StatusNormalClosure, "no ip address")
			}
		} else {
			httpError(w, "vm has no allocated IP address", http.StatusBadRequest)
		}
		return
	}

	user := r.URL.Query().Get("user")
	if user == "" {
		user = "compute"
	}

	sshPort := "22"
	if p := r.URL.Query().Get("port"); p != "" {
		sshPort = p
	}
	targetAddr := resolveVMSSHAddr(v, sshPort)

	s.touchVMActivity(r.Context(), v.ID)

	// 2. Raw Stream / ProxyCommand Mode: Full-duplex WebSocket <-> TCP bridging
	if isRawStream {
		opts, ok := s.checkWebSocketOrigin(w, r)
		if !ok {
			return
		}
		wsConn, err := websocket.Accept(w, r, opts)
		if err != nil {
			return
		}
		defer wsConn.Close(websocket.StatusInternalError, "session closed")

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		s.recordEvent("ssh.tunnel_attempt", getActor(r), vmID, "connected", 0, map[string]interface{}{
			"mode":        "raw_stream",
			"target":      v.ID,
			"worker_id":   v.WorkerID,
			"user":        user,
			"remote_addr": r.RemoteAddr,
			"timestamp":   time.Now().UTC().Format(time.RFC3339),
		})

		tcpConn, err := s.dialVMSSHWithRetry(ctx, v, targetAddr, sshDialRetryBudget)
		if err != nil {
			errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute SSH Error]\x1b[0m Connection to %s failed: %v\r\n", targetAddr, err)
			_ = wsConn.Write(ctx, websocket.MessageBinary, []byte(errMsg))
			_ = wsConn.Close(websocket.StatusInternalError, "tcp dial failed")
			return
		}
		defer tcpConn.Close()

		errc := make(chan error, 2)

		// WebSocket -> TCP
		go func() {
			for {
				msgType, data, rErr := wsConn.Read(ctx)
				if rErr != nil {
					errc <- rErr
					return
				}
				if len(data) > 0 {
					if _, wErr := tcpConn.Write(data); wErr != nil {
						errc <- wErr
						return
					}
				}
				_ = msgType
			}
		}()

		// TCP -> WebSocket
		go func() {
			buf := make([]byte, 32768)
			for {
				n, rErr := tcpConn.Read(buf)
				if n > 0 {
					if wErr := wsConn.Write(ctx, websocket.MessageBinary, buf[:n]); wErr != nil {
						errc <- wErr
						return
					}
				}
				if rErr != nil {
					errc <- rErr
					return
				}
			}
		}()

		select {
		case <-ctx.Done():
		case <-errc:
		}

		_ = tcpConn.Close()
		_ = wsConn.Close(websocket.StatusNormalClosure, "tunnel closed")
		return
	}

	// 3. Interactive PTY mode
	opts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		return
	}
	wsConn, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	defer wsConn.Close(websocket.StatusInternalError, "session closed")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	s.recordEvent("ssh.tunnel_attempt", getActor(r), vmID, "connected", 0, map[string]interface{}{
		"mode":        "interactive",
		"target":      v.ID,
		"worker_id":   v.WorkerID,
		"user":        user,
		"remote_addr": r.RemoteAddr,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	})

	var writeMu sync.Mutex
	safeWrite := func(typ websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsConn.Write(ctx, typ, data)
	}

	cmd := r.URL.Query().Get("cmd")
	if cmd == "" {
		cmd = r.URL.Query().Get("command")
	}

	ptyParam := r.URL.Query().Get("pty")
	usePTY := true
	if cmd != "" {
		usePTY = (ptyParam == "true" || ptyParam == "1")
	} else {
		usePTY = (ptyParam != "false" && ptyParam != "0")
	}

	cols := 80
	rows := 24
	if c := r.URL.Query().Get("cols"); c != "" {
		if val, convErr := strconv.Atoi(c); convErr == nil && val > 0 {
			cols = val
		}
	}
	if rw := r.URL.Query().Get("rows"); rw != "" {
		if val, convErr := strconv.Atoi(rw); convErr == nil && val > 0 {
			rows = val
		}
	}
	termType := r.URL.Query().Get("term")
	if termType == "" {
		termType = "xterm-256color"
	}

	sendExit := func(code int) {
		exitMsg, _ := json.Marshal(map[string]interface{}{
			"type": "exit",
			"code": code,
		})
		_ = safeWrite(websocket.MessageText, exitMsg)
	}

	if usePodmanAttach {
		inst := s.buildDriverSandboxInstance(v, cruntime.KindPodman)
		if cmd != "" {
			res, execErr := s.sandboxSvc.Exec(ctx, inst, cruntime.ExecRequest{
				Command: []string{"/bin/sh", "-c", cmd},
			})
			if execErr != nil {
				errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Container Exec Failed]\x1b[0m %v\r\n", execErr)
				_ = safeWrite(websocket.MessageText, []byte(errMsg))
				sendExit(255)
				_ = wsConn.Close(websocket.StatusNormalClosure, "exec failed")
				return
			}
			if len(res.Stdout) > 0 {
				_ = safeWrite(websocket.MessageBinary, res.Stdout)
			}
			if len(res.Stderr) > 0 {
				_ = safeWrite(websocket.MessageBinary, res.Stderr)
			}
			sendExit(res.ExitCode)
			_ = wsConn.Close(websocket.StatusNormalClosure, fmt.Sprintf("exit %d", res.ExitCode))
			return
		}

		consoleOpts := cruntime.ConsoleOpts{
			Rows:        parseConsoleDimension(r.URL.Query().Get("rows"), uint16(rows)),
			Cols:        parseConsoleDimension(r.URL.Query().Get("cols"), uint16(cols)),
			AttachStdin: true,
		}
		stream, openErr := s.sandboxSvc.OpenConsole(ctx, inst, consoleOpts)
		if openErr != nil {
			errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Container Attach Failed]\x1b[0m %v\r\n", openErr)
			_ = safeWrite(websocket.MessageText, []byte(errMsg))
			sendExit(255)
			_ = wsConn.Close(websocket.StatusNormalClosure, "console attach failed")
			return
		}
		s.bridgeConsoleStream(ctx, cancel, wsConn, stream, safeWrite)
		sendExit(0)
		_ = wsConn.Close(websocket.StatusNormalClosure, "exit 0")
		return
	}

	// When the caller explicitly supplies a password (-p), restrict SSH auth to
	// password-only so a disabled/wrong password never silently falls back to
	// host public-key authentication.
	var authMethods []ssh.AuthMethod
	if pwd := r.URL.Query().Get("password"); pwd != "" {
		authMethods = []ssh.AuthMethod{ssh.Password(pwd)}
	} else {
		authMethods = s.resolveSSHKey(v.SSHKeyPath, v.SSHPublicKey, v.SSHKeyName)
	}

	if len(authMethods) == 0 {
		errMsg := "\r\n\x1b[31;1m[Compute SSH Error]\x1b[0m No usable SSH private key found on host to authenticate into VM.\r\n"
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		sendExit(255)
		return
	}

	sshConfig := &ssh.ClientConfig{
		User:            user,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	dest := targetAddr
	rawConn, err := s.dialVMSSHWithRetry(ctx, v, dest, sshDialRetryBudget)
	var sshClient *ssh.Client
	if err == nil {
		ncc, chans, reqs, ccErr := ssh.NewClientConn(rawConn, dest, sshConfig)
		if ccErr != nil {
			_ = rawConn.Close()
			err = ccErr
		} else {
			sshClient = ssh.NewClient(ncc, chans, reqs)
		}
	}
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute SSH Connection Failed]\x1b[0m %v\r\n\r\n\x1b[33mEnsure the VM guest SSH service has finished initializing.\x1b[0m\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		sendExit(255)
		return
	}
	defer sshClient.Close()

	session, err := sshClient.NewSession()
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute SSH Session Failed]\x1b[0m %v\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		sendExit(255)
		return
	}
	defer session.Close()

	if usePTY {
		modes := ssh.TerminalModes{
			ssh.ECHO:          1,
			ssh.TTY_OP_ISPEED: 14400,
			ssh.TTY_OP_OSPEED: 14400,
		}
		if err := session.RequestPty(termType, rows, cols, modes); err != nil {
			errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute PTY Allocation Failed]\x1b[0m %v\r\n", err)
			_ = safeWrite(websocket.MessageText, []byte(errMsg))
			sendExit(255)
			_ = wsConn.Close(websocket.StatusNormalClosure, "pty failed")
			return
		}
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		sendExit(255)
		_ = wsConn.Close(websocket.StatusNormalClosure, "stdin pipe failed")
		return
	}
	var stdinMu sync.Mutex
	var stdinClosed bool
	closeStdin := func() {
		stdinMu.Lock()
		defer stdinMu.Unlock()
		if !stdinClosed {
			stdinClosed = true
			_ = stdinPipe.Close()
		}
	}
	defer closeStdin()

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		sendExit(255)
		_ = wsConn.Close(websocket.StatusNormalClosure, "stdout pipe failed")
		return
	}
	stderrPipe, err := session.StderrPipe()
	if err != nil {
		sendExit(255)
		_ = wsConn.Close(websocket.StatusNormalClosure, "stderr pipe failed")
		return
	}

	if cmd != "" {
		err = session.Start(cmd)
	} else {
		err = session.Shell()
	}
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Exec Failed]\x1b[0m %v\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		sendExit(255)
		_ = wsConn.Close(websocket.StatusNormalClosure, "exec failed")
		return
	}

	var outWG sync.WaitGroup
	outWG.Add(2)
	pipeOutput := func(rd io.Reader) {
		defer outWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := rd.Read(buf)
			if n > 0 {
				if wErr := safeWrite(websocket.MessageBinary, buf[:n]); wErr != nil {
					cancel()
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}
	go pipeOutput(stdoutPipe)
	go pipeOutput(stderrPipe)

	var sessionDone atomic.Bool

	// Inbound loop: WebSocket -> SSH stdin / resize / eof
	go func() {
		for {
			msgType, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				closeStdin()
				if !sessionDone.Load() {
					_ = session.Close()
				}
				return
			}
			if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
				var ctrl struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}
				if jErr := json.Unmarshal(data, &ctrl); jErr == nil {
					switch ctrl.Type {
					case "resize":
						if usePTY && ctrl.Cols > 0 && ctrl.Rows > 0 {
							_ = session.WindowChange(ctrl.Rows, ctrl.Cols)
						}
						continue
					case "eof":
						closeStdin()
						continue
					}
				}
			}
			stdinMu.Lock()
			if stdinClosed {
				stdinMu.Unlock()
				return
			}
			_, wErr := stdinPipe.Write(data)
			stdinMu.Unlock()
			if wErr != nil {
				return
			}
		}
	}()

	waitErr := session.Wait()
	sessionDone.Store(true)
	closeStdin()
	// Flush all buffered stdout/stderr before signalling exit so the client
	// never loses the tail of a short command.
	outWG.Wait()
	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*ssh.ExitError); ok {
			exitCode = exitErr.ExitStatus()
		} else {
			exitCode = 1
		}
	}
	exitMsg, _ := json.Marshal(map[string]interface{}{
		"type": "exit",
		"code": exitCode,
	})
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	writeMu.Lock()
	_ = wsConn.Write(closeCtx, websocket.MessageText, exitMsg)
	writeMu.Unlock()
	cancel()
	_ = wsConn.Close(websocket.StatusNormalClosure, fmt.Sprintf("exit %d", exitCode))
}

func (s *Server) handleVMTerminal(w http.ResponseWriter, r *http.Request, vmID string) {
	opts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		return
	}

	v, err := s.resolveAccessibleVM(r.Context(), r, vmID)
	if err != nil || v == nil {
		if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM not found: "+vmID+"\r\n"))
			_ = conn.Close(websocket.StatusNormalClosure, "vm not found")
		} else {
			httpError(w, "vm not found", http.StatusNotFound)
		}
		return
	}

	if !s.canAccessOwner(r, v.OwnerID) {
		if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM not found: "+vmID+"\r\n"))
			_ = conn.Close(websocket.StatusNormalClosure, "vm not found")
		} else {
			httpError(w, "vm not found", http.StatusNotFound)
		}
		return
	}

	if v.Status == db.StatusPaused {
		writeTerminalErr := func(wsMsg, httpMsg string) {
			if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(wsMsg))
				_ = conn.Close(websocket.StatusInternalError, "resume failed")
			} else {
				httpError(w, httpMsg, http.StatusInternalServerError)
			}
		}
		exec, execErr := s.executorForVM(v)
		if execErr != nil {
			writeTerminalErr(
				fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m Failed to wake paused VM '%s': %v\r\n", v.Name, execErr),
				fmt.Sprintf("failed to wake paused vm %s: %v", vmID, execErr),
			)
			return
		}
		out, uErr := exec.ResumeVM(r.Context(), v)
		if uErr != nil {
			writeTerminalErr(
				fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m Failed to wake paused VM '%s': %v\r\n", v.Name, uErr),
				fmt.Sprintf("failed to wake paused vm %s: %v", vmID, uErr),
			)
			return
		}
		if out != nil {
			v = out
			if v.Status == db.StatusRunning {
				s.schedulePostBootSetup(r.Context(), v)
			}
		}
		s.recordEvent("sandbox.resumed", getActor(r), vmID, "delivered", 25, map[string]interface{}{
			"reason": "terminal_wake",
		})
		s.broadcastClusterUpdate()
	}

	if !v.Status.IsActiveRunning() {
		if conn, wsErr := websocket.Accept(w, r, opts); wsErr == nil {
			msg := fmt.Sprintf("\r\n\x1b[33;1m[Compute Notice]\x1b[0m VM '%s' is currently %s.\r\nPlease start the instance to open an SSH terminal session.\r\n", v.Name, v.Status)
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
			_ = conn.Close(websocket.StatusNormalClosure, "vm not running")
		} else {
			httpError(w, fmt.Sprintf("vm %s is not running (status: %s)", vmID, v.Status), http.StatusBadRequest)
		}
		return
	}

	wsConn, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	defer wsConn.Close(websocket.StatusInternalError, "session closed")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.touchVMActivity(ctx, v.ID)

	var writeMu sync.Mutex
	safeWrite := func(typ websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsConn.Write(ctx, typ, data)
	}

	// If currently running startup script or build script, stream feedback logs first
	if val, ok := s.feedbackTrackers.Load(v.ID); ok {
		tracker := val.(*vmFeedbackTracker)
		subCh := make(chan []byte, 100)
		tracker.mu.Lock()
		initialBuf := make([]byte, len(tracker.buffer))
		copy(initialBuf, tracker.buffer)
		doneCh := tracker.done
		isDone := false
		select {
		case <-doneCh:
			isDone = true
		default:
			tracker.subscribers[subCh] = struct{}{}
		}
		tracker.mu.Unlock()

		if len(initialBuf) > 0 {
			_ = safeWrite(websocket.MessageText, initialBuf)
		}

		if !isDone {
			// Read and discard keyboard input from client while script is running,
			// but detect client disconnects.
			clientDone := make(chan struct{})
			go func() {
				for {
					_, _, rErr := wsConn.Read(ctx)
					if rErr != nil {
						close(clientDone)
						return
					}
				}
			}()

			streaming := true
			for streaming {
				select {
				case <-ctx.Done():
					streaming = false
				case <-clientDone:
					tracker.mu.Lock()
					delete(tracker.subscribers, subCh)
					tracker.mu.Unlock()
					return
				case chunk := <-subCh:
					if err := safeWrite(websocket.MessageText, chunk); err != nil {
						tracker.mu.Lock()
						delete(tracker.subscribers, subCh)
						tracker.mu.Unlock()
						return
					}
				case <-doneCh:
					for {
						select {
						case chunk := <-subCh:
							_ = safeWrite(websocket.MessageText, chunk)
						default:
							goto finishedDrain
						}
					}
				finishedDrain:
					streaming = false
				}
			}

			tracker.mu.Lock()
			delete(tracker.subscribers, subCh)
			tracker.mu.Unlock()
		}

		// Refresh VM state before proceeding to SSH
		if refreshed, gErr := s.getVMRecord(ctx, vmIdentifier(v)); gErr == nil && refreshed != nil {
			v = refreshed
		}
	}

	forceSSH := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force_ssh")), "true") ||
		strings.TrimSpace(r.URL.Query().Get("force_ssh")) == "1"
	if strings.EqualFold(strings.TrimSpace(v.Runtime), "podman") && !forceSSH && !vm.IsRemoteVM(v) && s.sandboxSvc != nil {
		consoleOpts := cruntime.ConsoleOpts{
			Rows:        parseConsoleDimension(r.URL.Query().Get("rows"), 30),
			Cols:        parseConsoleDimension(r.URL.Query().Get("cols"), 100),
			AttachStdin: true,
		}
		inst := s.buildDriverSandboxInstance(v, cruntime.KindPodman)
		_ = safeWrite(websocket.MessageText, []byte(fmt.Sprintf("\x1b[36m[Compute]\x1b[0m Attaching interactive shell to container %s...\r\n", v.Name)))
		stream, openErr := s.sandboxSvc.OpenConsole(ctx, inst, consoleOpts)
		if openErr != nil {
			errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Container Attach Failed]\x1b[0m %v\r\n", openErr)
			_ = safeWrite(websocket.MessageText, []byte(errMsg))
			_ = wsConn.Close(websocket.StatusNormalClosure, "console attach failed")
			return
		}
		s.bridgeConsoleStream(ctx, cancel, wsConn, stream, safeWrite)
		_ = safeWrite(websocket.MessageText, []byte("\r\n\x1b[33m[Container session closed]\x1b[0m\r\n"))
		_ = wsConn.Close(websocket.StatusNormalClosure, "session exited")
		return
	}

	if v.IPAddress == "" {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Error]\x1b[0m VM '%s' has no allocated IP address.\r\n", v.Name)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}

	user := r.URL.Query().Get("user")
	if user == "" {
		user = "compute"
	}

	authMethods := s.resolveSSHKey(v.SSHKeyPath, v.SSHPublicKey, v.SSHKeyName)
	if pwd := r.URL.Query().Get("password"); pwd != "" {
		authMethods = append(authMethods, ssh.Password(pwd))
	}

	if len(authMethods) == 0 {
		errMsg := "\r\n\x1b[31;1m[Compute SSH Error]\x1b[0m No usable SSH private key found on host to authenticate into VM.\r\n"
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}

	sshConfig := &ssh.ClientConfig{
		User:            user,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	dest := resolveVMSSHAddr(v, "22")
	if vm.IsRemoteVM(v) {
		_ = safeWrite(websocket.MessageText, []byte(fmt.Sprintf("\x1b[36m[Compute]\x1b[0m Establishing SSH terminal session to %s@%s via daemon tunnel (worker %s)...\r\n", user, dest, v.WorkerID)))
	} else {
		_ = safeWrite(websocket.MessageText, []byte(fmt.Sprintf("\x1b[36m[Compute]\x1b[0m Establishing SSH terminal session to %s@%s via daemon...\r\n", user, dest)))
	}

	rawConn, err := s.dialVMSSHWithRetry(ctx, v, dest, sshDialRetryBudget)
	var sshClient *ssh.Client
	if err == nil {
		ncc, chans, reqs, ccErr := ssh.NewClientConn(rawConn, dest, sshConfig)
		if ccErr != nil {
			_ = rawConn.Close()
			err = ccErr
		} else {
			sshClient = ssh.NewClient(ncc, chans, reqs)
		}
	}
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute SSH Connection Failed]\x1b[0m %v\r\n\r\n\x1b[33mEnsure the VM guest SSH service has finished initializing.\x1b[0m\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}
	defer sshClient.Close()

	session, err := sshClient.NewSession()
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute SSH Session Failed]\x1b[0m %v\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}
	defer session.Close()

	cols := 100
	rows := 30
	if c := r.URL.Query().Get("cols"); c != "" {
		if val, convErr := strconv.Atoi(c); convErr == nil && val > 0 {
			cols = val
		}
	}
	if rw := r.URL.Query().Get("rows"); rw != "" {
		if val, convErr := strconv.Atoi(rw); convErr == nil && val > 0 {
			rows = val
		}
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	termType := r.URL.Query().Get("term")
	if termType == "" {
		termType = "xterm-256color"
	}
	if err := session.RequestPty(termType, rows, cols, modes); err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute PTY Allocation Failed]\x1b[0m %v\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return
	}
	defer stdinPipe.Close()

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return
	}
	stderrPipe, err := session.StderrPipe()
	if err != nil {
		return
	}

	if err := session.Shell(); err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31;1m[Compute Shell Exec Failed]\x1b[0m %v\r\n", err)
		_ = safeWrite(websocket.MessageText, []byte(errMsg))
		return
	}

	var outWG sync.WaitGroup
	outWG.Add(2)
	pipeOutput := func(rd io.Reader) {
		defer outWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := rd.Read(buf)
			if n > 0 {
				if wErr := safeWrite(websocket.MessageBinary, buf[:n]); wErr != nil {
					cancel()
					return
				}
			}
			if rErr != nil {
				cancel()
				return
			}
		}
	}
	go pipeOutput(stdoutPipe)
	go pipeOutput(stderrPipe)

	// Inbound loop: WebSocket -> SSH stdin / resize
	go func() {
		defer cancel()
		for {
			msgType, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			if msgType == websocket.MessageText && len(data) > 0 && data[0] == "{"[0] {
				var ctrl struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}
				if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "resize" {
					if ctrl.Cols > 0 && ctrl.Rows > 0 {
						_ = session.WindowChange(ctrl.Rows, ctrl.Cols)
					}
					continue
				}
			}
			if _, wErr := stdinPipe.Write(data); wErr != nil {
				return
			}
		}
	}()

	_ = session.Wait()
	_ = safeWrite(websocket.MessageText, []byte("\r\n\x1b[33m[Session closed by remote host]\x1b[0m\r\n"))
	_ = wsConn.Close(websocket.StatusNormalClosure, "session exited")
}

// Worker and Job endpoints

func (s *Server) handleWorkerConnect(w http.ResponseWriter, r *http.Request) {
	var workerToken string
	if t := r.Header.Get("X-Worker-Token"); t != "" {
		workerToken = t
	} else if authHdr := r.Header.Get("Authorization"); strings.HasPrefix(authHdr, "Bearer ") {
		workerToken = strings.TrimPrefix(authHdr, "Bearer ")
	} else if t := r.URL.Query().Get("token"); t != "" {
		workerToken = t
	}

	var credNode *db.WorkerNode
	if st := s.getStore(); st != nil && strings.HasPrefix(workerToken, "cmpn_") {
		verifiedNode, credErr := st.VerifyNodeCredential(r.Context(), workerToken)
		if credErr != nil {
			http.Error(w, "unauthorized: "+credErr.Error(), http.StatusUnauthorized)
			return
		}
		credNode = verifiedNode
	} else if s.authEnabled() {
		if workerToken == "" {
			http.Error(w, "unauthorized: worker token required", http.StatusUnauthorized)
			return
		}

		st := s.getStore()
		if st == nil {
			http.Error(w, "unauthorized: store unavailable", http.StatusUnauthorized)
			return
		}

		if err := st.AuthorizeWorkerToken(r.Context(), workerToken, r.Header.Get("X-Worker-Name")); err != nil {
			http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
	}

	opts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		return
	}
	conn, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	conn.SetReadLimit(16 << 20)
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	_, msgBytes, err := conn.Read(ctx)
	if err != nil {
		return
	}
	var hello api.WorkerHello
	if err := json.Unmarshal(msgBytes, &hello); err != nil {
		return
	}

	tokenToConsume := hello.Token
	if tokenToConsume == "" {
		tokenToConsume = workerToken
	}

	st := s.getStore()

	var tokenRecord *db.WorkerToken
	if tokenToConsume != "" && st != nil {
		tokenRecord, _ = st.GetWorkerToken(ctx, tokenToConsume)
		if !s.authEnabled() {
			_, _ = st.ConsumeWorkerToken(ctx, tokenToConsume)
		}
	}

	// Resolve pool: credential node -> token.PoolID -> hello.PoolID -> "default"
	poolID := "default"
	if credNode != nil && strings.TrimSpace(credNode.PoolID) != "" {
		poolID = strings.TrimSpace(credNode.PoolID)
	} else if tokenRecord != nil && strings.TrimSpace(tokenRecord.PoolID) != "" {
		poolID = strings.TrimSpace(tokenRecord.PoolID)
	} else if strings.TrimSpace(hello.PoolID) != "" {
		poolID = strings.TrimSpace(hello.PoolID)
	}
	if strings.EqualFold(poolID, "default") || poolID == "pool_default" {
		poolID = "default"
	}
	if st != nil {
		if existingPool, err := st.GetWorkerPool(ctx, poolID); err == nil && existingPool == nil {
			_ = st.SaveWorkerPool(ctx, &db.WorkerPool{
				ID:         poolID,
				Name:       poolID,
				LabelsJSON: "{}",
				PolicyJSON: "{}",
			})
		}
	}

	workerName := strings.TrimSpace(hello.Name)
	workerID := strings.TrimSpace(hello.WorkerID)
	if credNode != nil {
		if credNode.ID != "" {
			workerID = credNode.ID
		}
		if workerName == "" && credNode.Name != "" {
			workerName = credNode.Name
		}
	}
	if workerID == "" {
		workerID = strings.TrimSpace(hello.ID)
	}
	if workerID == "" {
		workerID = workerName
	}
	if workerID == "" {
		workerID = fmt.Sprintf("nod_%s", uuid.NewString()[:8])
	}
	if workerName == "" {
		workerName = workerID
	}

	if st != nil {
		now := time.Now().UTC()
		mergedCaps := make(map[string]interface{}, len(hello.Capabilities)+3)
		for k, v := range hello.Capabilities {
			mergedCaps[k] = v
		}
		if hello.Version > 0 {
			if _, exists := mergedCaps["protocol_version"]; !exists {
				mergedCaps["protocol_version"] = hello.Version
			}
		}
		if len(hello.Features) > 0 {
			if _, exists := mergedCaps["features"]; !exists {
				mergedCaps["features"] = hello.Features
			}
		}
		if len(hello.Runtimes) > 0 {
			if _, exists := mergedCaps["runtimes"]; !exists {
				mergedCaps["runtimes"] = hello.Runtimes
			}
		}
		capJSON, _ := json.Marshal(mergedCaps)
		existing, _ := st.GetWorkerNode(ctx, workerID)
		policy, _ := st.GetSchedulingPolicy(ctx)

		status := "ready"
		createdAt := now
		if existing != nil {
			if existing.Status == "cordoned" || existing.Status == "draining" {
				status = existing.Status
			}
			if !existing.CreatedAt.IsZero() {
				createdAt = existing.CreatedAt
			}
		}

		physVCPUs := capabilityInt(hello.Capabilities, "vcpus", "cpus")
		physMemMB := capabilityInt(hello.Capabilities, "memory_mb")
		physDiskMB := capabilityInt(hello.Capabilities, "disk_mb")

		allocVCPUs := physVCPUs
		if physVCPUs > policy.HostReservedVCPUs {
			allocVCPUs = physVCPUs - policy.HostReservedVCPUs
		} else if physVCPUs > 0 {
			allocVCPUs = 1
		}
		allocMemMB := physMemMB
		if physMemMB > policy.HostReservedMemoryMB+256 {
			allocMemMB = physMemMB - policy.HostReservedMemoryMB
		}
		allocDiskMB := physDiskMB
		if physDiskMB > policy.HostReservedDiskMB {
			allocDiskMB = physDiskMB - policy.HostReservedDiskMB
		}
		if existing != nil {
			if existing.AllocatedVCPUs > 0 {
				allocVCPUs = existing.AllocatedVCPUs
			}
			if existing.AllocatedMemMB > 0 {
				allocMemMB = existing.AllocatedMemMB
			}
			if existing.AllocatedDiskMB > 0 {
				allocDiskMB = existing.AllocatedDiskMB
			}
		}
		if maxV := capabilityInt(hello.Capabilities, "max_vcpus"); maxV > 0 && (allocVCPUs == 0 || maxV < allocVCPUs) {
			allocVCPUs = maxV
		}
		if maxM := capabilityInt(hello.Capabilities, "max_memory_mb"); maxM > 0 && (allocMemMB == 0 || maxM < allocMemMB) {
			allocMemMB = maxM
		}
		if maxD := capabilityInt(hello.Capabilities, "max_disk_mb"); maxD > 0 && (allocDiskMB == 0 || maxD < allocDiskMB) {
			allocDiskMB = maxD
		}
		// Never advertise more schedulable capacity than the worker physically
		// reported, even if max_* config is larger.
		if physVCPUs > 0 && allocVCPUs > physVCPUs {
			allocVCPUs = physVCPUs
		}
		if physMemMB > 0 && allocMemMB > physMemMB {
			allocMemMB = physMemMB
		}
		if physDiskMB > 0 && allocDiskMB > physDiskMB {
			allocDiskMB = physDiskMB
		}

		workerFCVersion := s.fcVersion
		if hello.Capabilities != nil {
			if rawFC, ok := hello.Capabilities["firecracker_version"].(string); ok && strings.TrimSpace(rawFC) != "" {
				workerFCVersion = strings.TrimSpace(rawFC)
			}
		}

		runtimesJSON := "{}"
		if len(hello.Runtimes) > 0 {
			if b, err := json.Marshal(hello.Runtimes); err == nil {
				runtimesJSON = string(b)
			}
		}
		featuresJSON := "[]"
		if len(hello.Features) > 0 {
			if b, err := json.Marshal(hello.Features); err == nil {
				featuresJSON = string(b)
			}
		}
		protoVer := hello.Version
		if protoVer <= 0 {
			protoVer = 1
		}

		underlayIP := workerUnderlayIPFromRequest(hello.Capabilities, r)
		if existing != nil && existing.UnderlayIP != "" && !isLoopbackOrUnspecifiedIP(existing.UnderlayIP) && isLoopbackOrUnspecifiedIP(underlayIP) {
			underlayIP = existing.UnderlayIP
		}
		node := &db.WorkerNode{
			ID:               workerID,
			Name:             workerName,
			PoolID:           poolID,
			Role:             "worker",
			Status:           status,
			Arch:             hello.Architecture,
			TotalVCPUs:       physVCPUs,
			TotalMemMB:       physMemMB,
			TotalDiskMB:      physDiskMB,
			AllocatedVCPUs:   allocVCPUs,
			AllocatedMemMB:   allocMemMB,
			AllocatedDiskMB:  allocDiskMB,
			PhysicalVCPUs:    physVCPUs,
			PhysicalMemMB:    physMemMB,
			PhysicalDiskMB:   physDiskMB,
			AgentVersion:     hello.AgentVersion,
			FCVersion:        workerFCVersion,
			UnderlayIP:       underlayIP,
			CapabilitiesJSON: string(capJSON),
			RuntimesJSON:     runtimesJSON,
			ProtocolVersion:  protoVer,
			FeaturesJSON:     featuresJSON,
			LastHeartbeat:    &now,
			CreatedAt:        createdAt,
			UpdatedAt:        now,
		}
		s.enrichWorkerNodes([]*db.WorkerNode{node})
		_ = st.SaveWorkerNode(ctx, node)
		s.broadcastNodeJoined(node, hello.Runtimes)
	}

	ack := api.WorkerHelloAck{
		WorkerMessage: api.WorkerMessage{
			Version:  1,
			Type:     "worker.hello_ack",
			ID:       uuid.NewString(),
			WorkerID: workerID,
		},
		Accepted:            true,
		WorkerID:            workerID,
		PoolID:              poolID,
		HeartbeatIntervalMS: 10000,
	}
	ackBytes, _ := json.Marshal(ack)
	if err := conn.Write(ctx, websocket.MessageText, ackBytes); err != nil {
		return
	}

	workerObj := scheduler.NewWorker(workerID, poolID, hello.Capabilities, conn)
	if st != nil {
		if persisted, err := st.GetWorkerNode(ctx, workerID); err == nil && persisted != nil && persisted.Status != "" && persisted.Status != "offline" {
			workerObj.SetStatus(persisted.Status)
		}
	}
	if err := s.workers.Register(workerObj); err != nil {
		return
	}
	s.getReconciler().markConnected(workerID)
	defer func() {
		workerObj.WithStatusLock(func() {
			if st != nil {
				if cur, connected := s.workers.Get(workerID); !connected || cur == workerObj {
					s.getReconciler().markOffline(workerID, time.Now().UTC())
					if existing, err := st.GetWorkerNode(context.Background(), workerID); err == nil && existing != nil && existing.Status != "cordoned" && existing.Status != "revoked" {
						_ = st.UpdateWorkerNodeStatus(context.Background(), workerID, "offline")
					}
				}
			}
		})
		s.broadcastClusterUpdate()
	}()
	s.broadcastClusterUpdate()
	log.Printf("[computed] worker enrolled id=%s pool=%s arch=%s vcpus=%d mem=%dMB disk=%dMB",
		workerID,
		poolID,
		hello.Architecture,
		capabilityInt(hello.Capabilities, "vcpus", "cpus"),
		capabilityInt(hello.Capabilities, "memory_mb"),
		capabilityInt(hello.Capabilities, "disk_mb"),
	)
	go s.reconcileWorkerState(context.Background(), workerID)
	go s.convergeWorker(context.Background(), workerID, "system:auto-converge", "default", false)
	if s.scheduler != nil {
		go func() {
			_, _ = s.scheduler.ScheduleNext(context.Background())
		}()
	}

	handler := func(c context.Context, wrk *scheduler.Worker, env api.WorkerMessage, raw json.RawMessage) error {
		switch env.Type {
		case "worker.provision.progress":
			s.handleWorkerProvisionProgressFrame(wrk.ID, raw)
			return nil
		case "worker.capabilities":
			var capsMsg api.WorkerCapabilities
			if err := json.Unmarshal(raw, &capsMsg); err == nil {
				_ = s.applyWorkerCapabilitiesUpdate(c, wrk.ID, capsMsg.Capabilities, capsMsg.Runtimes, capsMsg.Features)
			}
			return nil
		}
		if s.scheduler != nil {
			return s.scheduler.HandleWorkerMessage(c, wrk, env, []byte(raw))
		}
		return nil
	}

	_ = s.workers.ServeStream(ctx, workerObj, handler)
}

func (s *Server) handleWorkerTokens(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()

	// Check for DELETE /api/v1/worker-tokens/:id
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/worker-tokens")
	path = strings.TrimPrefix(path, "/")

	if r.Method == http.MethodDelete && path != "" {
		deleteTarget := path
		if strings.HasPrefix(path, "tok_") {
			if tokens, err := st.ListWorkerTokens(ctx); err == nil {
				for _, t := range tokens {
					if t != nil && workerTokenMaskID(t.Token) == path {
						deleteTarget = t.Token
						break
					}
				}
			}
		}
		if err := st.DeleteWorkerToken(ctx, deleteTarget); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.recordEvent("worker_token.deleted", getActor(r), path, "delivered", 10, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		tokens, err := st.ListWorkerTokens(ctx)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if tokens == nil {
			tokens = []*db.WorkerToken{}
		}
		out := make([]api.WorkerTokenResponse, 0, len(tokens))
		for _, t := range tokens {
			maskID := workerTokenMaskID(t.Token)
			prefix := maskID
			expUnix := t.ExpiresAt.Unix()
			out = append(out, api.WorkerTokenResponse{
				ID:        maskID,
				Name:      t.Name,
				Prefix:    prefix,
				PoolID:    t.PoolID,
				ExpiresAt: &expUnix,
				CreatedAt: t.CreatedAt.Unix(),
			})
		}
		json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var req api.WorkerTokenCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		poolID := strings.TrimSpace(req.PoolID)
		name := req.Name
		// An empty name means "unbound": the daemon binds the token to the
		// first worker that enrolls with it, and that worker may reconnect
		// later. A caller-supplied name pins enrollment to a worker name.
		tokenStr := fmt.Sprintf("mft_%s", uuid.NewString()[:16])
		expiresAt := time.Now().UTC().Add(30 * time.Minute)
		now := time.Now().UTC()

		token := &db.WorkerToken{
			Token:      tokenStr,
			Name:       name,
			PoolID:     poolID,
			LabelsJSON: "{}",
			ExpiresAt:  expiresAt,
			CreatedAt:  now,
		}
		if err := st.SaveWorkerToken(ctx, token); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		s.recordEvent("worker_token.created", getActor(r), name, "delivered", 15, map[string]interface{}{
			"pool_id":      poolID,
			"token_prefix": tokenStr[:8],
		})

		w.WriteHeader(http.StatusCreated)
		expUnix := expiresAt.Unix()
		_ = json.NewEncoder(w).Encode(api.WorkerTokenResponse{
			ID:        tokenStr,
			Name:      name,
			Token:     tokenStr,
			Prefix:    tokenStr[:8],
			PoolID:    poolID,
			ExpiresAt: &expUnix,
			CreatedAt: now.Unix(),
		})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func capabilityInt(m map[string]interface{}, keys ...string) int {
	if m == nil {
		return 0
	}
	for _, k := range keys {
		val, ok := m[k]
		if !ok || val == nil {
			continue
		}
		switch v := val.(type) {
		case int:
			if v > 0 {
				return v
			}
		case int64:
			if v > 0 {
				return int(v)
			}
		case uint64:
			if v > 0 {
				return int(v)
			}
		case float64:
			if v > 0 {
				return int(v)
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				return int(n)
			}
		}
	}
	return 0
}

func (s *Server) enrichWorkerNodes(nodes []*db.WorkerNode) {
	var fallbackVCPUs, fallbackMemMB, fallbackDiskMB int
	if s.hasLocalRuntime() {
		limits := s.vmMgr.GetResourceLimits()
		fallbackVCPUs, fallbackMemMB, fallbackDiskMB = getHostResources(limits.MaxTotalVCPUs, limits.MaxTotalMemoryMB, int(limits.MaxTotalDiskMB))
	}

	var allVMs []*db.VM
	var allVols []*db.Volume
	var allTpls []*db.Template
	var allImgs []*db.CustomImage
	hasLocal := false
	for _, n := range nodes {
		if n != nil && n.ID == "nod_host_local" && s.hasLocalRuntime() {
			hasLocal = true
			break
		}
	}
	ctx := context.Background()
	st := s.getStore()
	if st != nil {
		allVMs, _ = st.ListVMs(ctx)
		if hasLocal {
			allVols, _ = st.ListVolumes(ctx)
			if tpls, err := st.ListTemplates(ctx); err == nil {
				allTpls = tpls
			}
			if imgs, err := st.ListImages(ctx); err == nil {
				allImgs = imgs
			}
		}
	}

	for _, n := range nodes {
		if n.CapabilitiesJSON != "" {
			var caps map[string]interface{}
			if err := json.Unmarshal([]byte(n.CapabilitiesJSON), &caps); err == nil {
				if v := capabilityInt(caps, "vcpus", "cpus"); v > 0 {
					if n.PhysicalVCPUs == 0 {
						n.PhysicalVCPUs = v
					}
					if n.TotalVCPUs == 0 {
						n.TotalVCPUs = v
					}
				}
				if v := capabilityInt(caps, "memory_mb"); v > 0 {
					if n.PhysicalMemMB == 0 {
						n.PhysicalMemMB = v
					}
					if n.TotalMemMB == 0 {
						n.TotalMemMB = v
					}
				}
				if v := capabilityInt(caps, "disk_mb"); v > 0 {
					if n.PhysicalDiskMB == 0 {
						n.PhysicalDiskMB = v
					}
					if n.TotalDiskMB == 0 {
						n.TotalDiskMB = v
					}
				}
				if v := capabilityInt(caps, "memory_available_mb"); v > 0 && n.AvailableMemMB == 0 {
					n.AvailableMemMB = v
				}
				if v := capabilityInt(caps, "disk_available_mb"); v > 0 && n.AvailableDiskMB == 0 {
					n.AvailableDiskMB = v
				}
				if n.Arch == "" {
					if arch, ok := caps["architecture"].(string); ok && arch != "" {
						n.Arch = arch
					}
				}
			}
		}
		if n.ID == "nod_host_local" {
			if n.TotalVCPUs == 0 && fallbackVCPUs > 0 {
				n.TotalVCPUs = fallbackVCPUs
			}
			if n.TotalMemMB == 0 && fallbackMemMB > 0 {
				n.TotalMemMB = fallbackMemMB
			}
			if n.TotalDiskMB == 0 && fallbackDiskMB > 0 {
				n.TotalDiskMB = fallbackDiskMB
			}
		}
		if n.PhysicalVCPUs == 0 {
			n.PhysicalVCPUs = n.TotalVCPUs
		}
		if n.PhysicalMemMB == 0 {
			n.PhysicalMemMB = n.TotalMemMB
		}
		if n.PhysicalDiskMB == 0 {
			n.PhysicalDiskMB = n.TotalDiskMB
		}
		if n.Arch == "" {
			n.Arch = runtime.GOARCH
		}
		if n.AgentVersion == "" {
			n.AgentVersion = version.Version
		}
		if n.FCVersion == "" {
			n.FCVersion = s.fcVersion
		}
		if n.UnderlayIP == "" {
			n.UnderlayIP = "127.0.0.1"
		}

		// Compute live usage from VMs (and volumes/templates/images for nod_host_local)
		usedVCPUs, usedMemMB, usedDiskMB, runningVMs := 0, 0, 0, 0
		for _, v := range allVMs {
			belongs := v.WorkerID == n.ID || (n.ID == "nod_host_local" && v.WorkerID == "")
			if !belongs {
				continue
			}
			usedDiskMB += v.DiskMB
			// Only running or queued sandboxes hold host RAM and vCPUs; stopped,
			// created, paused (SSD-snapshotted), and failed sandboxes consume disk only.
			if v.Status.IsActiveRunning() || v.Status == db.StatusQueued {
				usedMemMB += v.MemoryMB
				usedVCPUs += v.VCPUs
			}
			if v.Status.IsActiveRunning() {
				runningVMs++
			}
		}
		if n.ID == "nod_host_local" {
			for _, vol := range allVols {
				if strings.HasPrefix(vol.ID, "vol_root_") || vol.Path == "" {
					continue
				}
				usedDiskMB += vol.SizeGB * 1024 * (1 + vol.Snapshots)
			}
			for _, tpl := range allTpls {
				if tpl == nil {
					continue
				}
				if tpl.DiskMB > 0 {
					usedDiskMB += tpl.DiskMB
				} else if tpl.DiskPath != "" {
					usedDiskMB += int(vm.FileAllocatedMB(tpl.DiskPath))
				}
			}
			for _, img := range allImgs {
				if img == nil || img.Status == db.ImageStatusFailed {
					continue
				}
				if img.SizeMB > 0 {
					usedDiskMB += img.SizeMB
				} else if img.RootfsPath != "" {
					usedDiskMB += int(vm.FileAllocatedMB(img.RootfsPath))
				}
			}
			if n.AvailableMemMB == 0 && s.vmMgr != nil {
				n.AvailableMemMB = int(s.vmMgr.HostMemoryAvailableMB())
			}
			if n.AvailableDiskMB == 0 && s.vmMgr != nil {
				n.AvailableDiskMB = int(s.vmMgr.HostDiskAvailableMB())
			}
		} else if s.workers != nil {
			if rw, ok := s.workers.Get(n.ID); ok && rw != nil {
				_, _, _, _, metrics := rw.SnapshotState()
				if v := capabilityInt(metrics, "memory_available_mb"); v > 0 {
					n.AvailableMemMB = v
				}
				if v := capabilityInt(metrics, "disk_available_mb"); v > 0 {
					n.AvailableDiskMB = v
				}
			}
		}
		n.RunningVMs = runningVMs
		n.UsedVCPUs = usedVCPUs
		n.UsedMemMB = usedMemMB
		n.UsedDiskMB = usedDiskMB
	}
}

// workerUnderlayIP extracts the node's network address from its capability map.
func workerUnderlayIP(caps map[string]interface{}) string {
	return workerUnderlayIPFromRequest(caps, nil)
}

// workerUnderlayIPFromRequest extracts the node's network address from its
// capability map, falling back to the observed HTTP peer IP when the reported
// address is missing, unspecified, or loopback on a non-loopback connection.
func workerUnderlayIPFromRequest(caps map[string]interface{}, r *http.Request) string {
	reported := ""
	if caps != nil {
		if v, ok := caps["underlay_ip"].(string); ok {
			reported = strings.TrimSpace(v)
		}
	}
	if reported != "" && !isLoopbackOrUnspecifiedIP(reported) {
		if ip := net.ParseIP(reported); ip != nil {
			if v4 := ip.To4(); v4 != nil {
				return v4.String()
			}
			return ip.String()
		}
		return reported
	}
	if peer := requestPeerIP(r); peer != "" && !isLoopbackOrUnspecifiedIP(peer) {
		return peer
	}
	if reported != "" {
		return reported
	}
	return "127.0.0.1"
}

func isLoopbackOrUnspecifiedIP(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

func requestPeerIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	remote = strings.Trim(remote, "[]")
	remoteIP := net.ParseIP(remote)
	// Trust forwarding headers only when the immediate peer is loopback (local proxy).
	if remoteIP != nil && remoteIP.IsLoopback() {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			for _, part := range strings.Split(xff, ",") {
				cand := strings.Trim(strings.TrimSpace(part), "[]")
				if ip := net.ParseIP(cand); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
					if v4 := ip.To4(); v4 != nil {
						return v4.String()
					}
					return ip.String()
				}
			}
		}
		if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
			if ip := net.ParseIP(xri); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				if v4 := ip.To4(); v4 != nil {
					return v4.String()
				}
				return ip.String()
			}
		}
	}
	if remoteIP != nil {
		if v4 := remoteIP.To4(); v4 != nil {
			return v4.String()
		}
		return remoteIP.String()
	}
	return ""
}

func (s *Server) handleWorkers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		json.NewEncoder(w).Encode([]*db.WorkerNode{})
		return
	}
	ctx := r.Context()

	// Refresh nod_host_local heartbeat & limits live from host when local runtime is active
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
			if err := st.SaveWorkerNode(ctx, localNode); err != nil {
				log.Printf("[workers] warning saving local node: %v", err)
			}
		}
	}

	nodes, err := st.ListWorkerNodes(ctx)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.enrichWorkerNodes(nodes)
	if nodes == nil {
		nodes = []*db.WorkerNode{}
	}
	json.NewEncoder(w).Encode(nodes)
}

func (s *Server) handleWorkerActions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/workers/")
	path = strings.TrimPrefix(path, "/api/v1/nodes/")
	path = strings.Trim(path, "/")
	if path == "" {
		httpError(w, "worker id required", http.StatusBadRequest)
		return
	}

	// Alias /api/v1/workers/tokens[/<id>] to /api/v1/worker-tokens[/<id>].
	if path == "tokens" || strings.HasPrefix(path, "tokens/") {
		clone := r.Clone(r.Context())
		clone.URL.Path = "/api/v1/worker-" + path
		s.handleWorkerTokens(w, clone)
		return
	}

	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()

	// Support POST /api/v1/workers/reconcile
	if path == "reconcile" {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		nodes, err := st.ListWorkerNodes(ctx)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		now := time.Now().UTC()
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if n.ID == "nod_host_local" {
				if s.hasLocalRuntime() {
					n.LastHeartbeat = &now
					if n.Status != "cordoned" {
						n.Status = "ready"
					}
				} else {
					n.Status = "offline"
				}
				_ = st.SaveWorkerNode(ctx, n)
				continue
			}
			if s.workers != nil {
				if rw, connected := s.workers.Get(n.ID); connected && rw != nil {
					_, liveStatus, _, _, _ := rw.SnapshotState()
					n.LastHeartbeat = &now
					if liveStatus != "" && n.Status != "cordoned" && n.Status != "draining" {
						n.Status = liveStatus
					}
					_ = st.SaveWorkerNode(ctx, n)
					continue
				}
			}
			if n.Status != "cordoned" && n.Status != "revoked" {
				n.Status = "offline"
				_ = st.SaveWorkerNode(ctx, n)
			}
		}
		summary := s.reconcileClusterOnce(ctx, true)
		s.broadcastClusterUpdate()
		s.recordEvent("worker.reconciled_all", getActor(r), "all", "delivered", 20, map[string]interface{}{
			"count":                len(nodes),
			"reconciled_workers":   summary.ReconciledWorkers,
			"failed_workers":       summary.FailedWorkers,
			"updated_vms":          summary.UpdatedVMs,
			"adopted_vms":          summary.AdoptedVMs,
			"rebound_vms":          summary.ReboundVMs,
			"conflicts":            summary.Conflicts,
			"dangling_vms_stopped": summary.DanglingVMsStopped,
			"orphan_vms_detected":  summary.OrphanVMsDetected,
		})
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":                     "reconciled",
			"count":                      len(nodes),
			"reaped_workers":             summary.ReapedWorkers,
			"reconciled_workers":         summary.ReconciledWorkers,
			"failed_workers":             summary.FailedWorkers,
			"updated_vms":                summary.UpdatedVMs,
			"adopted_vms":                summary.AdoptedVMs,
			"rebound_vms":                summary.ReboundVMs,
			"conflicts":                  summary.Conflicts,
			"dangling_vms_stopped":       summary.DanglingVMsStopped,
			"deleted_worker_vms_stopped": summary.DeletedWorkerVMs,
			"offline_worker_vms_stopped": summary.OfflineWorkerVMs,
			"orphan_vms_detected":        summary.OrphanVMsDetected,
		})
		return
	}

	parts := strings.Split(path, "/")
	id := parts[0]
	resolveNodeID := func() string {
		if existing, err := st.GetWorkerNode(ctx, id); err == nil && existing != nil && existing.ID != "" {
			return existing.ID
		}
		return id
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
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
			json.NewEncoder(w).Encode(node)
		case http.MethodPatch, http.MethodPut:
			s.handleWorkerUpdate(w, r, id)
		case http.MethodDelete:
			nodeID := resolveNodeID()
			if s.workers != nil {
				s.workers.Disconnect(nodeID, "worker deleted")
			}
			if err := st.DeleteWorkerNode(ctx, nodeID); err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.getReconciler().forgetWorker(nodeID)
			s.reconcileDeletedWorkerVMs(ctx, nodeID)
			s.recordEvent("worker.deleted", getActor(r), nodeID, "delivered", 15, nil)
			w.WriteHeader(http.StatusNoContent)
		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	action := parts[1]
	switch action {
	case "shell":
		s.handleWorkerShell(w, r, id)
		return
	case "provisions":
		s.handleWorkerProvisionsList(w, r, id)
		return
	case "profile":
		s.handleWorkerProfile(w, r, id)
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch action {
	case "probe":
		s.handleWorkerProbe(w, r, id)
	case "provision":
		s.handleWorkerProvision(w, r, id)
	case "converge":
		s.handleWorkerConverge(w, r, id)
	case "decommission":
		s.handleWorkerDecommission(w, r, id)
	case "revoke":
		s.handleNodeRevoke(w, r, id)
	case "cordon":
		nodeID := resolveNodeID()
		var rw *scheduler.Worker
		if s.workers != nil {
			rw, _ = s.workers.Get(nodeID)
		}
		var saveErr error
		apply := func() {
			saveErr = st.UpdateWorkerNodeStatus(ctx, nodeID, "cordoned")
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
		s.broadcastClusterUpdate()
		s.recordEvent("worker.cordon", getActor(r), nodeID, "delivered", 15, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": "cordoned"})
	case "uncordon":
		nodeID := resolveNodeID()
		newStatus := "offline"
		var rw *scheduler.Worker
		if s.workers != nil {
			rw, _ = s.workers.Get(nodeID)
		}
		var saveErr error
		apply := func() {
			if nodeID == "nod_host_local" && s.hasLocalRuntime() {
				newStatus = "ready"
			} else if rw != nil {
				newStatus = "ready"
				rw.SetStatus("ready")
			}
			saveErr = st.UpdateWorkerNodeStatus(ctx, nodeID, newStatus)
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
		if rw != nil && newStatus == "ready" {
			_ = s.workers.Send(ctx, nodeID, api.WorkerMessage{
				Version:  1,
				Type:     "worker.undrain",
				ID:       uuid.NewString(),
				WorkerID: nodeID,
			})
		}
		if newStatus == "ready" && s.scheduler != nil {
			go func() {
				_, _ = s.scheduler.ScheduleNext(context.Background())
			}()
		}
		s.broadcastClusterUpdate()
		s.recordEvent("worker.uncordon", getActor(r), nodeID, "delivered", 15, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": newStatus})
	case "drain":
		nodeID := resolveNodeID()
		var rw *scheduler.Worker
		if s.workers != nil {
			rw, _ = s.workers.Get(nodeID)
		}
		var saveErr error
		apply := func() {
			saveErr = st.UpdateWorkerNodeStatus(ctx, nodeID, "draining")
			if saveErr == nil && rw != nil {
				rw.SetStatus("draining")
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
		if rw != nil {
			_ = s.workers.Send(ctx, nodeID, api.WorkerDrain{
				WorkerMessage: api.WorkerMessage{
					Version:  1,
					Type:     "worker.drain",
					ID:       uuid.NewString(),
					WorkerID: nodeID,
				},
				Reason: "drain requested via control plane API",
			})
		}
		s.broadcastClusterUpdate()
		s.recordEvent("worker.drain", getActor(r), id, "delivered", 15, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": "draining"})
	case "reconcile":
		node, err := st.GetWorkerNode(ctx, id)
		if err != nil || node == nil {
			httpError(w, "worker not found", http.StatusNotFound)
			return
		}
		now := time.Now().UTC()
		if id == "nod_host_local" {
			if s.hasLocalRuntime() {
				node.LastHeartbeat = &now
				if node.Status != "cordoned" {
					node.Status = "ready"
				}
			} else {
				node.Status = "offline"
			}
		} else if s.workers != nil {
			if rw, connected := s.workers.Get(id); connected && rw != nil {
				_, liveStatus, _, _, _ := rw.SnapshotState()
				node.LastHeartbeat = &now
				if liveStatus != "" && node.Status != "cordoned" && node.Status != "draining" {
					node.Status = liveStatus
				} else if node.Status != "cordoned" && node.Status != "draining" {
					node.Status = "ready"
				}
				s.reconcileWorkerState(ctx, id)
			} else if node.Status != "cordoned" {
				node.Status = "offline"
			}
		} else if node.Status != "cordoned" {
			node.Status = "offline"
		}
		if err := st.SaveWorkerNode(ctx, node); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		s.recordEvent("worker.reconcile", getActor(r), id, "delivered", 15, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": node.Status})
	case "migrate":
		s.handleWorkerMigrate(w, r, id)
	default:
		httpError(w, "unknown action", http.StatusNotFound)
	}
}

func (s *Server) handlePools(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	switch r.Method {
	case http.MethodGet:
		pools, err := st.ListWorkerPools(r.Context())
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if pools == nil {
			pools = []*db.WorkerPool{}
		}
		json.NewEncoder(w).Encode(pools)
	case http.MethodPost:
		var req api.PoolCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			httpError(w, "pool name is required", http.StatusBadRequest)
			return
		}
		existing, err := st.GetWorkerPool(r.Context(), name)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if existing != nil {
			httpError(w, fmt.Sprintf("pool %q already exists", name), http.StatusConflict)
			return
		}
		pool := &db.WorkerPool{
			ID:         uuid.NewString(),
			Name:       name,
			LabelsJSON: "{}",
			PolicyJSON: "{}",
			CreatedAt:  time.Now().UTC(),
			UpdatedAt:  time.Now().UTC(),
		}
		if err := st.SaveWorkerPool(r.Context(), pool); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(pool)
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePoolActions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/pools/"), "/")
	if rest == "" {
		httpError(w, "pool id required", http.StatusBadRequest)
		return
	}
	parts := strings.Split(rest, "/")
	id := parts[0]
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	if len(parts) > 1 {
		if len(parts) == 2 && parts[1] == "migrate" {
			if r.Method != http.MethodPost {
				httpError(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handlePoolMigrate(w, r, id)
			return
		}
		httpError(w, "unknown pool action", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		pool, err := st.GetWorkerPool(r.Context(), id)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if pool == nil {
			httpError(w, "pool not found", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(pool)
	case http.MethodDelete:
		if strings.EqualFold(strings.TrimSpace(id), "default") || strings.TrimSpace(id) == "pool_default" {
			httpError(w, "cannot delete the default pool", http.StatusBadRequest)
			return
		}
		if err := st.DeleteWorkerPool(r.Context(), id); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusNoContent)
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	switch r.Method {
	case http.MethodGet:
		jobs, err := s.listAccessibleJobs(r.Context(), r)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if jobs == nil {
			jobs = []*db.Job{}
		}
		json.NewEncoder(w).Encode(jobs)
	case http.MethodPost:
		ctx := r.Context()
		var req api.JobCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		ownerID, isAdmin, ok := s.callerIdentity(r)
		if !ok {
			httpError(w, "authentication required", http.StatusUnauthorized)
			return
		}

		isImageBuild := req.Type == "image-build" || req.Type == "image.build" || req.Spec.TargetTemplate != ""
		if isImageBuild {
			targetTpl := strings.TrimSpace(req.Spec.TargetTemplate)
			if targetTpl == "" {
				targetTpl = strings.TrimSpace(req.Spec.RepoName)
			}
			if targetTpl == "" {
				targetTpl = strings.TrimSpace(req.RepoName)
			}
			if targetTpl == "" {
				httpError(w, "target_template name is required for image build jobs", http.StatusBadRequest)
				return
			}
			for _, ch := range targetTpl {
				if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
					httpError(w, fmt.Sprintf("invalid template name '%s': must contain only letters, numbers, dashes, underscores, and dots", targetTpl), http.StatusBadRequest)
					return
				}
			}
			if queuedJobs, err := st.ListQueuedJobs(ctx); err == nil {
				for _, qj := range queuedJobs {
					if qj.OwnerID == ownerID && (qj.Type == "image-build" || qj.Type == "image.build") {
						var qspec api.JobSpec
						if err := json.Unmarshal([]byte(qj.SpecJSON), &qspec); err == nil {
							if strings.EqualFold(qspec.TargetTemplate, targetTpl) {
								httpError(w, fmt.Sprintf("an image build for template '%s' is already in progress", targetTpl), http.StatusBadRequest)
								return
							}
						}
					}
				}
			}
			req.Spec.TargetTemplate = targetTpl
			if req.Type == "" {
				req.Type = "image-build"
			}
			if req.Spec.ImageID == "" {
				req.Spec.ImageID = "ubuntu-24"
			}
			if req.Spec.VCPUs <= 0 {
				req.Spec.VCPUs = 2
			}
			if req.Spec.MemoryMB <= 0 {
				req.Spec.MemoryMB = 2048
			}
			if req.Spec.DiskMB <= 0 {
				req.Spec.DiskMB = 10240
			}
		}

		// Normalize default image to Ubuntu 24.04 LTS (Item #14)
		req.Spec.ImageID = normalizeCIImageID(req.Spec.ImageID)

		// Verify caller ownership of any referenced GitHub connection so a tenant
		// can never attach another tenant's RepoID and extract their GITHUB_TOKEN.
		repoID := strings.TrimSpace(req.RepoID)
		if repoID != "" {
			conn, connErr := st.GetGitHubConnection(ctx, repoID)
			if connErr != nil {
				httpError(w, connErr.Error(), http.StatusInternalServerError)
				return
			}
			if conn == nil || !s.canAccessOwner(r, conn.OwnerID) {
				httpError(w, "connected repository not found", http.StatusNotFound)
				return
			}
			if strings.TrimSpace(req.RepoURL) == "" && strings.TrimSpace(req.Spec.RepoURL) == "" {
				req.RepoURL = conn.RepoURL
			}
			if strings.TrimSpace(req.RepoName) == "" && strings.TrimSpace(req.Spec.RepoName) == "" {
				req.RepoName = conn.Name
			}
		}

		// The job image is owner-scoped when it names a custom image or a
		// template. Without this check a tenant could boot another tenant's
		// private image through the worker/job pipeline.
		if req.Spec.ImageID != "" {
			ctx := r.Context()
			img, imgErr := s.resolveAccessibleImage(ctx, r, req.Spec.ImageID)
			if imgErr != nil {
				httpError(w, imgErr.Error(), http.StatusInternalServerError)
				return
			}
			if img != nil {
				req.Spec.ImageID = imageIdentifier(img)
			} else {
				tpl, tplErr := s.resolveAccessibleTemplate(ctx, r, req.Spec.ImageID)
				if tplErr != nil {
					httpError(w, tplErr.Error(), http.StatusInternalServerError)
					return
				}
				if tpl != nil {
					req.Spec.ImageID = templateIdentifier(tpl)
				} else if !s.isPlatformBaseImage(req.Spec.ImageID) {
					if globalImg, _ := s.getImageRecord(ctx, req.Spec.ImageID); globalImg != nil {
						httpError(w, "image not found", http.StatusNotFound)
						return
					} else if globalTpl, _ := s.getTemplateRecord(ctx, req.Spec.ImageID); globalTpl != nil {
						httpError(w, "image not found", http.StatusNotFound)
						return
					}
				}
			}
		}
		// Jobs provision and run a sandbox, so both creation and concurrent-run
		// quotas apply before the job is accepted.
		jobVCPUs, jobMemoryMB, jobDiskMB := s.estimateRequestResources(ctx, vm.CreateRequest{
			Image:    req.Spec.ImageID,
			VCPUs:    req.Spec.VCPUs,
			MemoryMB: req.Spec.MemoryMB,
			DiskMB:   req.Spec.DiskMB,
		})
		if err := s.enforceCreateQuota(ctx, r, ownerID, jobVCPUs, jobMemoryMB, jobDiskMB); err != nil {
			httpError(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		if err := s.enforceRunQuota(ctx, r, &db.VM{OwnerID: ownerID, VCPUs: jobVCPUs, MemoryMB: jobMemoryMB, DiskMB: jobDiskMB}); err != nil {
			httpError(w, err.Error(), http.StatusTooManyRequests)
			return
		}

		source := strings.TrimSpace(req.Source)
		if source == "" {
			source = strings.TrimSpace(req.Spec.Source)
		}
		if source == "" {
			source = "cli"
		}
		repoURL := strings.TrimSpace(req.RepoURL)
		if repoURL == "" {
			repoURL = strings.TrimSpace(req.Spec.RepoURL)
		}
		repoName := strings.TrimSpace(req.RepoName)
		if repoName == "" {
			repoName = strings.TrimSpace(req.Spec.RepoName)
		}
		branch := strings.TrimSpace(req.Branch)
		if branch == "" {
			branch = strings.TrimSpace(req.Spec.Branch)
		}
		commitSHA := strings.TrimSpace(req.CommitSHA)
		if commitSHA == "" {
			commitSHA = strings.TrimSpace(req.Spec.CommitSHA)
		}

		// Persist the control-plane authorization decision with the job so the
		// worker can honour the same owner scope after a restart. Client-supplied
		// values are always overwritten here.
		req.Spec.AllowCrossOwner = isAdmin
		req.Spec.AuthorizedOwnerIDs = nil
		if !isAdmin {
			req.Spec.AuthorizedOwnerIDs = s.ownerIDsFor(r)
		}
		req.Spec.Source = source
		if repoURL != "" {
			req.Spec.RepoURL = repoURL
		}
		if repoName != "" {
			req.Spec.RepoName = repoName
		}
		if branch != "" {
			req.Spec.Branch = branch
		}
		if commitSHA != "" {
			req.Spec.CommitSHA = commitSHA
		}

		var (
			envJSON    string
			baseImage  string
			templateID string
		)
		if req.Spec.Environment != nil {
			if b, err := json.Marshal(req.Spec.Environment); err == nil {
				envJSON = string(b)
			}
			baseImage = req.Spec.Environment.BaseImage
			templateID = req.Spec.Environment.Template
		}
		if baseImage == "" {
			baseImage = req.Spec.ImageID
		}
		if templateID == "" && req.Spec.TargetTemplate != "" {
			templateID = req.Spec.TargetTemplate
		}

		specJSON, _ := json.Marshal(req.Spec)
		jobID := fmt.Sprintf("job_%s", uuid.NewString()[:8])
		now := time.Now().UTC()
		job := &db.Job{
			ID:              jobID,
			OwnerID:         ownerID,
			PoolID:          req.PoolID,
			Type:            req.Type,
			State:           "queued",
			Priority:        req.Priority,
			SpecJSON:        string(specJSON),
			RepoID:          strings.TrimSpace(req.RepoID),
			RepoURL:         repoURL,
			RepoName:        repoName,
			Branch:          branch,
			CommitSHA:       commitSHA,
			Source:          source,
			EnvironmentJSON: envJSON,
			BaseImage:       baseImage,
			TemplateID:      templateID,
			QueuedAt:        now,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if job.Type == "" {
			job.Type = "command"
		}
		if err := st.SaveJob(r.Context(), job); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		s.recordEvent("ci.job.queued", getActor(r), job.ID, "delivered", 15, map[string]interface{}{
			"type":     job.Type,
			"priority": job.Priority,
			"source":   job.Source,
			"repo_url": job.RepoURL,
		})

		if s.scheduler != nil {
			go func() {
				_, _ = s.scheduler.ScheduleNext(context.Background())
			}()
		} else if s.jobRunner != nil {
			go func() {
				s.jobRunner.TryStart(context.Background(), job, req.Spec)
			}()
		}

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(job)
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleJobActions(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/ci/jobs/")
	path = strings.TrimPrefix(path, "/api/v1/jobs/")
	parts := strings.Split(path, "/")
	id := parts[0]
	if id == "" {
		httpError(w, "job id required", http.StatusBadRequest)
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}

	job, err := st.GetJob(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if job == nil {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}
	// Multi-tenant authorization check
	if !s.canAccessOwner(r, job.OwnerID) {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		json.NewEncoder(w).Encode(job)
		return
	}

	action := parts[1]
	switch action {
	case "cancel":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		_ = st.UpdateJobState(r.Context(), id, "canceled", "")
		if s.jobRunner != nil {
			s.jobRunner.Cancel(id)
		}
		if job.WorkerID != "" && job.WorkerID != "nod_host_local" && s.workers != nil {
			_ = s.workers.Send(r.Context(), job.WorkerID, api.WorkerCancel{
				WorkerMessage: api.WorkerMessage{
					Version:  1,
					Type:     "worker.cancel",
					ID:       uuid.NewString(),
					WorkerID: job.WorkerID,
					JobID:    job.ID,
				},
				Reason: "canceled via API",
			})
		}
		s.broadcastClusterUpdate()
		s.recordEvent("ci.job.cancelled", getActor(r), id, "delivered", 15, nil)
		json.NewEncoder(w).Encode(map[string]string{"status": "canceled"})
	case "logs":
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		logs, err := st.GetJobLogs(r.Context(), id)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if logs == nil {
			logs = []*db.JobLog{}
		}
		json.NewEncoder(w).Encode(logs)
	case "phases":
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		phases, err := s.vmMgr.GetStore().ListJobPhasesByJob(r.Context(), id)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if phases == nil {
			phases = []*db.JobPhase{}
		}
		json.NewEncoder(w).Encode(phases)
	default:
		httpError(w, "unknown action", http.StatusNotFound)
	}
}
