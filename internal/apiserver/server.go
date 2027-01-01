package apiserver

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/apiserver/handlers"
	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// Config configures a control-plane API Server.
type Config struct {
	Store         *store.Store
	Scheduler     *scheduler.Scheduler
	Hub           *nodelink.Hub
	Artifacts     *artifact.Service
	Metrics       *telemetry.ComputeMetrics
	Logger        *slog.Logger
	JWTSecret     []byte
	TokenTTL      time.Duration
	RateLimitRPS  float64
	RateLimitBst  int
	AllowedOrigin string
	GUIHandler    http.Handler
	DownloadsDir  string
	InstallScript []byte
}

// Server exposes the Compute control-plane REST/WebSocket API.
type Server struct {
	cfg          Config
	auth         *Authenticator
	limiter      *TenantRateLimiter
	loginLimiter *LoginRateLimiter
	quotaLocks   *tenantQuotaLocks
	deps         *handlers.Deps
	handler      http.Handler
}

type authBridge struct {
	auth *Authenticator
}

func (b authBridge) AuthenticateUser(ctx context.Context, username, password string) (*model.User, error) {
	return b.auth.AuthenticateUser(ctx, username, password)
}

func (b authBridge) IssueToken(user *model.User) (string, time.Time, error) {
	return b.auth.IssueToken(user)
}

func (b authBridge) HashPassword(password string) (string, error) {
	return HashPassword(password)
}

func (b authBridge) GenerateAPIKey() (string, string, string, error) {
	return GenerateAPIKey()
}

func (b authBridge) GenerateNodeToken() (string, string, error) {
	return GenerateNodeToken()
}

func (b authBridge) PrincipalFrom(ctx context.Context) *handlers.Principal {
	p := PrincipalFromContext(ctx)
	if p == nil {
		return nil
	}
	return &handlers.Principal{
		UserID:     p.UserID,
		Username:   p.Username,
		TenantID:   p.TenantID,
		Role:       p.Role,
		Scopes:     p.Scopes,
		AuthMethod: p.AuthMethod,
	}
}

type quotaBridge struct {
	store *store.Store
	locks *tenantQuotaLocks
}

func (q quotaBridge) CheckSandboxQuota(ctx context.Context, tenantID string, req model.ResourceVector, traceID string) error {
	return CheckSandboxQuota(ctx, q.store, tenantID, req, traceID)
}

func (q quotaBridge) CheckSandboxUpdateQuota(ctx context.Context, tenantID, sandboxID string, req model.ResourceVector, traceID string) error {
	return CheckSandboxUpdateQuota(ctx, q.store, tenantID, sandboxID, req, traceID)
}

func (q quotaBridge) CheckVolumeQuota(ctx context.Context, tenantID string, sizeMB int64, traceID string) error {
	return CheckVolumeQuota(ctx, q.store, tenantID, sizeMB, traceID)
}

func (q quotaBridge) CheckVolumeResizeQuota(ctx context.Context, tenantID string, deltaMB int64, traceID string) error {
	return CheckVolumeResizeQuota(ctx, q.store, tenantID, deltaMB, traceID)
}

func (q quotaBridge) CheckNetworkQuota(ctx context.Context, tenantID string, traceID string) error {
	return CheckNetworkQuota(ctx, q.store, tenantID, traceID)
}

func (q quotaBridge) LockTenant(tenantID string) func() {
	if q.locks == nil {
		return func() {}
	}
	return q.locks.lock(tenantID)
}

// New constructs a new API Server with all domain routes and middleware wired.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = telemetry.NewComputeMetrics(nil)
	}

	auth := NewAuthenticator(cfg.Store, cfg.JWTSecret, cfg.TokenTTL)
	limiter := NewTenantRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBst)
	loginLimiter := NewLoginRateLimiter(0, 0, 0, 0)
	quotaLocks := newTenantQuotaLocks()

	deps := &handlers.Deps{
		Store:         cfg.Store,
		Scheduler:     cfg.Scheduler,
		Hub:           cfg.Hub,
		Artifacts:     cfg.Artifacts,
		Metrics:       cfg.Metrics,
		Logger:        cfg.Logger,
		Auth:          authBridge{auth: auth},
		Quotas:        quotaBridge{store: cfg.Store, locks: quotaLocks},
		LoginLimiter:  loginLimiter,
		AllowedOrigin: cfg.AllowedOrigin,
		DownloadsDir:  cfg.DownloadsDir,
		InstallScript: cfg.InstallScript,
	}

	s := &Server{
		cfg:          cfg,
		auth:         auth,
		limiter:      limiter,
		loginLimiter: loginLimiter,
		quotaLocks:   quotaLocks,
		deps:         deps,
	}
	s.handler = s.buildHandler()
	return s
}

// Handler returns the root http.Handler for the API Server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Authenticator returns the server's Authenticator.
func (s *Server) Authenticator() *Authenticator {
	return s.auth
}

// Limiter returns the server's per-tenant APF TenantRateLimiter.
func (s *Server) Limiter() *TenantRateLimiter {
	return s.limiter
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	d := s.deps

	protectRead := func(scope string, fn http.HandlerFunc) http.Handler {
		return wrapAuth(s.auth, s.limiter, false, scope, fn)
	}
	protectWrite := func(scope string, fn http.HandlerFunc) http.Handler {
		return wrapAuth(s.auth, s.limiter, true, scope, fn)
	}

	// --- Public System & Auth Endpoints ---
	mux.HandleFunc("GET /api/v1/health", d.Health)
	mux.HandleFunc("GET /api/v1/ready", d.Ready)
	mux.HandleFunc("GET /api/v1/version", d.Version)
	mux.HandleFunc("GET /metrics", d.ServeMetrics)
	mux.HandleFunc("POST /api/v1/auth/login", d.Login)
	mux.HandleFunc("GET /api/v1/join/install.sh", d.ServeJoinInstallScript)
	mux.HandleFunc("GET /api/v1/downloads/{filename}", d.ServeBinaryDownload)

	// --- Authenticated System Endpoints ---
	mux.Handle("GET /api/v1/capabilities", protectRead("system:read", d.Capabilities))
	mux.Handle("GET /api/v1/overview", protectRead("system:read", d.Overview))

	// --- Auth / Users / API Keys / Tenants / Audit ---
	mux.Handle("GET /api/v1/auth/me", protectRead("", d.AuthMe))
	mux.Handle("GET /api/v1/users", protectRead("users:read", d.ListUsers))
	mux.Handle("POST /api/v1/users", protectWrite("users:write", d.CreateUser))
	mux.Handle("GET /api/v1/users/{id}", protectRead("users:read", d.GetUser))
	mux.Handle("DELETE /api/v1/users/{id}", protectWrite("users:write", d.DeleteUser))

	mux.Handle("GET /api/v1/api-keys", protectRead("api-keys:read", d.ListAPIKeys))
	mux.Handle("POST /api/v1/api-keys", protectWrite("api-keys:write", d.CreateAPIKey))
	mux.Handle("DELETE /api/v1/api-keys/{id}", protectWrite("api-keys:write", d.DeleteAPIKey))

	mux.Handle("GET /api/v1/tenants", protectRead("tenants:read", d.ListTenants))
	mux.Handle("POST /api/v1/tenants", protectWrite("tenants:write", d.CreateTenant))
	mux.Handle("GET /api/v1/tenants/{id}", protectRead("tenants:read", d.GetTenant))
	mux.Handle("PATCH /api/v1/tenants/{id}", protectWrite("tenants:write", d.UpdateTenant))
	mux.Handle("DELETE /api/v1/tenants/{id}", protectWrite("tenants:write", d.DeleteTenant))

	mux.Handle("GET /api/v1/audit", protectRead("audit:read", d.ListAuditEvents))

	// --- Nodes & Node Tokens ---
	mux.Handle("GET /api/v1/nodes", protectRead("nodes:read", d.ListNodes))
	mux.Handle("GET /api/v1/nodes/{id}", protectRead("nodes:read", d.GetNode))
	mux.Handle("PATCH /api/v1/nodes/{id}", protectWrite("nodes:write", d.UpdateNode))
	mux.Handle("DELETE /api/v1/nodes/{id}", protectWrite("nodes:write", d.DeleteNode))
	mux.Handle("POST /api/v1/node-tokens", protectWrite("node-tokens:write", d.CreateNodeToken))
	mux.Handle("GET /api/v1/node-tokens", protectRead("node-tokens:read", d.ListNodeTokens))
	mux.Handle("DELETE /api/v1/node-tokens/{id}", protectWrite("node-tokens:write", d.DeleteNodeToken))

	// --- Sandboxes ---
	mux.Handle("GET /api/v1/sandboxes", protectRead("sandboxes:read", d.ListSandboxes))
	mux.Handle("POST /api/v1/sandboxes", protectWrite("sandboxes:write", d.CreateSandbox))
	mux.Handle("POST /api/v1/sandboxes/bulk", protectWrite("sandboxes:write", d.BulkCreateSandboxes))
	mux.Handle("POST /api/v1/sandboxes/bulk-action", protectWrite("sandboxes:write", d.BulkSandboxAction))
	mux.Handle("GET /api/v1/sandboxes/{id}", protectRead("sandboxes:read", d.GetSandbox))
	mux.Handle("PATCH /api/v1/sandboxes/{id}", protectWrite("sandboxes:write", d.UpdateSandbox))
	mux.Handle("DELETE /api/v1/sandboxes/{id}", protectWrite("sandboxes:write", d.DeleteSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/start", protectWrite("sandboxes:write", d.StartSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/stop", protectWrite("sandboxes:write", d.StopSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/pause", protectWrite("sandboxes:write", d.PauseSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/resume", protectWrite("sandboxes:write", d.ResumeSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/hibernate", protectWrite("sandboxes:write", d.HibernateSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/exec", protectWrite("sandboxes:write", d.ExecSandbox))
	mux.Handle("GET /api/v1/sandboxes/{id}/console", protectWrite("sandboxes:write", d.ConsoleSandbox))

	// --- Jobs ---
	mux.Handle("GET /api/v1/jobs", protectRead("jobs:read", d.ListJobs))
	mux.Handle("POST /api/v1/jobs", protectWrite("jobs:write", d.CreateJob))
	mux.Handle("GET /api/v1/jobs/{id}", protectRead("jobs:read", d.GetJob))
	mux.Handle("DELETE /api/v1/jobs/{id}", protectWrite("jobs:write", d.DeleteJob))

	// --- Networks ---
	mux.Handle("GET /api/v1/networks", protectRead("networks:read", d.ListNetworks))
	mux.Handle("POST /api/v1/networks", protectWrite("networks:write", d.CreateNetwork))
	mux.Handle("GET /api/v1/networks/{id}", protectRead("networks:read", d.GetNetwork))
	mux.Handle("DELETE /api/v1/networks/{id}", protectWrite("networks:write", d.DeleteNetwork))
	mux.Handle("GET /api/v1/networks/{id}/endpoints", protectRead("networks:read", d.ListNetworkEndpoints))

	// --- Volumes ---
	mux.Handle("GET /api/v1/volumes", protectRead("volumes:read", d.ListVolumes))
	mux.Handle("POST /api/v1/volumes", protectWrite("volumes:write", d.CreateVolume))
	mux.Handle("GET /api/v1/volumes/{id}", protectRead("volumes:read", d.GetVolume))
	mux.Handle("PATCH /api/v1/volumes/{id}/resize", protectWrite("volumes:write", d.ResizeVolume))
	mux.Handle("DELETE /api/v1/volumes/{id}", protectWrite("volumes:write", d.DeleteVolume))
	mux.Handle("POST /api/v1/volumes/{id}/snapshots", protectWrite("volumes:write", d.CreateVolumeSnapshot))
	mux.Handle("GET /api/v1/volumes/{id}/snapshots", protectRead("volumes:read", d.ListVolumeSnapshots))
	mux.Handle("POST /api/v1/volumes/{id}/attach", protectWrite("volumes:write", d.AttachVolume))
	mux.Handle("POST /api/v1/volumes/{id}/detach", protectWrite("volumes:write", d.DetachVolume))

	// --- Artifacts ---
	mux.Handle("GET /api/v1/artifacts", protectRead("artifacts:read", d.ListArtifacts))
	mux.Handle("POST /api/v1/artifacts", protectWrite("artifacts:write", d.CreateArtifact))
	mux.Handle("GET /api/v1/artifacts/{id}", protectRead("artifacts:read", d.GetArtifact))
	mux.Handle("DELETE /api/v1/artifacts/{id}", protectWrite("artifacts:write", d.DeleteArtifact))
	if s.cfg.Artifacts != nil {
		blobHandler := http.StripPrefix("/api/v1/artifacts/blobs", s.cfg.Artifacts.Handler())
		mux.Handle("/api/v1/artifacts/blobs/", wrapArtifactBlobAuth(s.auth, s.limiter, blobHandler))
	}

	// --- Migrations ---
	mux.Handle("GET /api/v1/migrations", protectRead("migrations:read", d.ListMigrations))
	mux.Handle("POST /api/v1/migrations", protectWrite("migrations:write", d.CreateMigration))
	mux.Handle("GET /api/v1/migrations/{id}", protectRead("migrations:read", d.GetMigration))
	mux.Handle("DELETE /api/v1/migrations/{id}", protectWrite("migrations:write", d.DeleteMigration))

	// --- Ingress & Port Forwards ---
	mux.Handle("GET /api/v1/ingress", protectRead("ingress:read", d.ListIngress))
	mux.Handle("POST /api/v1/ingress", protectWrite("ingress:write", d.CreateIngress))
	mux.Handle("DELETE /api/v1/ingress/{id}", protectWrite("ingress:write", d.DeleteIngress))
	mux.Handle("GET /api/v1/port-forwards", protectRead("port-forwards:read", d.ListPortForwards))
	mux.Handle("POST /api/v1/port-forwards", protectWrite("port-forwards:write", d.CreatePortForward))
	mux.Handle("DELETE /api/v1/port-forwards/{id}", protectWrite("port-forwards:write", d.DeletePortForward))

	// --- Watch WebSocket ---
	mux.Handle("GET /api/v1/watch", protectRead("watch:read", d.Watch))

	// --- NodeLink Hub Transport ---
	if s.cfg.Hub != nil {
		nlHandler := s.cfg.Hub.HTTPHandler()
		mux.Handle("/api/v1/nodelink", nlHandler)
		mux.Handle("/api/v1/nodelink/", nlHandler)
	}

	// --- Optional Embedded GUI SPA Fallback & Pre-Mux Traversal Guard ---
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.EscapedPath()
		if strings.HasPrefix(r.URL.Path, "/api/v1/downloads/") || strings.HasPrefix(rawPath, "/api/v1/downloads/") {
			if strings.Contains(r.URL.Path, "..") || strings.Contains(strings.ToLower(rawPath), "..") || strings.Contains(strings.ToLower(rawPath), "%2e") {
				handlers.WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "invalid download filename", handlers.TraceID(r)))
				return
			}
		}
		if s.cfg.GUIHandler != nil && !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/metrics" {
			s.cfg.GUIHandler.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})

	h := panicRecoveryMiddleware(s.cfg.Logger, root)
	h = metricsMiddleware(s.cfg.Metrics, h)
	h = correlationMiddleware(s.cfg.Logger, h)
	h = securityHeadersMiddleware(s.cfg.AllowedOrigin, h)
	return h
}
