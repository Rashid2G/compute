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
	cfg     Config
	auth    *Authenticator
	limiter *TenantRateLimiter
	deps    *handlers.Deps
	handler http.Handler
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
}

func (q quotaBridge) CheckSandboxQuota(ctx context.Context, tenantID string, req model.ResourceVector, traceID string) error {
	return CheckSandboxQuota(ctx, q.store, tenantID, req, traceID)
}

func (q quotaBridge) CheckVolumeQuota(ctx context.Context, tenantID string, sizeMB int64, traceID string) error {
	return CheckVolumeQuota(ctx, q.store, tenantID, sizeMB, traceID)
}

func (q quotaBridge) CheckNetworkQuota(ctx context.Context, tenantID string, traceID string) error {
	return CheckNetworkQuota(ctx, q.store, tenantID, traceID)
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

	deps := &handlers.Deps{
		Store:         cfg.Store,
		Scheduler:     cfg.Scheduler,
		Hub:           cfg.Hub,
		Artifacts:     cfg.Artifacts,
		Metrics:       cfg.Metrics,
		Logger:        cfg.Logger,
		Auth:          authBridge{auth: auth},
		Quotas:        quotaBridge{store: cfg.Store},
		DownloadsDir:  cfg.DownloadsDir,
		InstallScript: cfg.InstallScript,
	}

	s := &Server{
		cfg:     cfg,
		auth:    auth,
		limiter: limiter,
		deps:    deps,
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

	protect := func(fn http.HandlerFunc) http.Handler {
		return wrapAuth(s.auth, s.limiter, fn)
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
	mux.Handle("GET /api/v1/capabilities", protect(d.Capabilities))
	mux.Handle("GET /api/v1/overview", protect(d.Overview))

	// --- Auth / Users / API Keys / Tenants / Audit ---
	mux.Handle("GET /api/v1/auth/me", protect(d.AuthMe))
	mux.Handle("GET /api/v1/users", protect(d.ListUsers))
	mux.Handle("POST /api/v1/users", protect(d.CreateUser))
	mux.Handle("GET /api/v1/users/{id}", protect(d.GetUser))
	mux.Handle("DELETE /api/v1/users/{id}", protect(d.DeleteUser))

	mux.Handle("GET /api/v1/api-keys", protect(d.ListAPIKeys))
	mux.Handle("POST /api/v1/api-keys", protect(d.CreateAPIKey))
	mux.Handle("DELETE /api/v1/api-keys/{id}", protect(d.DeleteAPIKey))

	mux.Handle("GET /api/v1/tenants", protect(d.ListTenants))
	mux.Handle("POST /api/v1/tenants", protect(d.CreateTenant))
	mux.Handle("GET /api/v1/tenants/{id}", protect(d.GetTenant))
	mux.Handle("PATCH /api/v1/tenants/{id}", protect(d.UpdateTenant))
	mux.Handle("DELETE /api/v1/tenants/{id}", protect(d.DeleteTenant))

	mux.Handle("GET /api/v1/audit", protect(d.ListAuditEvents))

	// --- Nodes & Node Tokens ---
	mux.Handle("GET /api/v1/nodes", protect(d.ListNodes))
	mux.Handle("GET /api/v1/nodes/{id}", protect(d.GetNode))
	mux.Handle("PATCH /api/v1/nodes/{id}", protect(d.UpdateNode))
	mux.Handle("DELETE /api/v1/nodes/{id}", protect(d.DeleteNode))
	mux.Handle("POST /api/v1/node-tokens", protect(d.CreateNodeToken))
	mux.Handle("GET /api/v1/node-tokens", protect(d.ListNodeTokens))
	mux.Handle("DELETE /api/v1/node-tokens/{id}", protect(d.DeleteNodeToken))

	// --- Sandboxes ---
	mux.Handle("GET /api/v1/sandboxes", protect(d.ListSandboxes))
	mux.Handle("POST /api/v1/sandboxes", protect(d.CreateSandbox))
	mux.Handle("POST /api/v1/sandboxes/bulk", protect(d.BulkCreateSandboxes))
	mux.Handle("POST /api/v1/sandboxes/bulk-action", protect(d.BulkSandboxAction))
	mux.Handle("GET /api/v1/sandboxes/{id}", protect(d.GetSandbox))
	mux.Handle("PATCH /api/v1/sandboxes/{id}", protect(d.UpdateSandbox))
	mux.Handle("DELETE /api/v1/sandboxes/{id}", protect(d.DeleteSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/start", protect(d.StartSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/stop", protect(d.StopSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/pause", protect(d.PauseSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/resume", protect(d.ResumeSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/hibernate", protect(d.HibernateSandbox))
	mux.Handle("POST /api/v1/sandboxes/{id}/exec", protect(d.ExecSandbox))
	mux.Handle("GET /api/v1/sandboxes/{id}/console", protect(d.ConsoleSandbox))

	// --- Jobs ---
	mux.Handle("GET /api/v1/jobs", protect(d.ListJobs))
	mux.Handle("POST /api/v1/jobs", protect(d.CreateJob))
	mux.Handle("GET /api/v1/jobs/{id}", protect(d.GetJob))
	mux.Handle("DELETE /api/v1/jobs/{id}", protect(d.DeleteJob))

	// --- Networks ---
	mux.Handle("GET /api/v1/networks", protect(d.ListNetworks))
	mux.Handle("POST /api/v1/networks", protect(d.CreateNetwork))
	mux.Handle("GET /api/v1/networks/{id}", protect(d.GetNetwork))
	mux.Handle("DELETE /api/v1/networks/{id}", protect(d.DeleteNetwork))
	mux.Handle("GET /api/v1/networks/{id}/endpoints", protect(d.ListNetworkEndpoints))

	// --- Volumes ---
	mux.Handle("GET /api/v1/volumes", protect(d.ListVolumes))
	mux.Handle("POST /api/v1/volumes", protect(d.CreateVolume))
	mux.Handle("GET /api/v1/volumes/{id}", protect(d.GetVolume))
	mux.Handle("PATCH /api/v1/volumes/{id}/resize", protect(d.ResizeVolume))
	mux.Handle("DELETE /api/v1/volumes/{id}", protect(d.DeleteVolume))
	mux.Handle("POST /api/v1/volumes/{id}/snapshots", protect(d.CreateVolumeSnapshot))
	mux.Handle("GET /api/v1/volumes/{id}/snapshots", protect(d.ListVolumeSnapshots))
	mux.Handle("POST /api/v1/volumes/{id}/attach", protect(d.AttachVolume))
	mux.Handle("POST /api/v1/volumes/{id}/detach", protect(d.DetachVolume))

	// --- Artifacts ---
	mux.Handle("GET /api/v1/artifacts", protect(d.ListArtifacts))
	mux.Handle("POST /api/v1/artifacts", protect(d.CreateArtifact))
	mux.Handle("GET /api/v1/artifacts/{id}", protect(d.GetArtifact))
	mux.Handle("DELETE /api/v1/artifacts/{id}", protect(d.DeleteArtifact))
	if s.cfg.Artifacts != nil {
		blobHandler := http.StripPrefix("/api/v1/artifacts/blobs", s.cfg.Artifacts.Handler())
		mux.Handle("/api/v1/artifacts/blobs/", blobHandler)
	}

	// --- Migrations ---
	mux.Handle("GET /api/v1/migrations", protect(d.ListMigrations))
	mux.Handle("POST /api/v1/migrations", protect(d.CreateMigration))
	mux.Handle("GET /api/v1/migrations/{id}", protect(d.GetMigration))
	mux.Handle("DELETE /api/v1/migrations/{id}", protect(d.DeleteMigration))

	// --- Ingress & Port Forwards ---
	mux.Handle("GET /api/v1/ingress", protect(d.ListIngress))
	mux.Handle("POST /api/v1/ingress", protect(d.CreateIngress))
	mux.Handle("DELETE /api/v1/ingress/{id}", protect(d.DeleteIngress))
	mux.Handle("GET /api/v1/port-forwards", protect(d.ListPortForwards))
	mux.Handle("POST /api/v1/port-forwards", protect(d.CreatePortForward))
	mux.Handle("DELETE /api/v1/port-forwards/{id}", protect(d.DeletePortForward))

	// --- Watch WebSocket ---
	mux.Handle("GET /api/v1/watch", protect(d.Watch))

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

	h := metricsMiddleware(s.cfg.Metrics, root)
	h = correlationMiddleware(s.cfg.Logger, h)
	h = securityHeadersMiddleware(s.cfg.AllowedOrigin, h)
	return h
}
