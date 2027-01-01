// Package handlers contains thin, declarative HTTP and WebSocket domain handlers
// for the Compute control-plane API server. Handlers perform zero SQL and zero
// DB mutations inside GET endpoints.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// Principal identifies the authenticated caller for a request.
type Principal struct {
	UserID     string
	Username   string
	TenantID   string
	Role       string
	Scopes     []string
	AuthMethod string
}

// IsAdmin reports whether p has the admin role.
func (p *Principal) IsAdmin() bool {
	return p != nil && p.Role == "admin"
}

// CanWrite reports whether p is permitted to perform mutating operations.
func (p *Principal) CanWrite() bool {
	return p != nil && (p.Role == "admin" || p.Role == "member")
}

// LoginRateLimiter throttles brute-force login attempts.
type LoginRateLimiter interface {
	AllowLogin(remoteAddr, username string) bool
}

// AuthService bridges authentication and secret generation helpers into handlers
// without creating an import cycle with internal/apiserver.
type AuthService interface {
	AuthenticateUser(ctx context.Context, username, password string) (*model.User, error)
	IssueToken(user *model.User) (string, time.Time, error)
	HashPassword(password string) (string, error)
	GenerateAPIKey() (plaintext, prefix, keyHash string, err error)
	GenerateNodeToken() (plaintext, tokenHash string, err error)
	PrincipalFrom(ctx context.Context) *Principal
}

// QuotaChecker validates resource quotas for a tenant prior to persistence.
type QuotaChecker interface {
	CheckSandboxQuota(ctx context.Context, tenantID string, req model.ResourceVector, traceID string) error
	CheckSandboxUpdateQuota(ctx context.Context, tenantID, sandboxID string, req model.ResourceVector, traceID string) error
	CheckVolumeQuota(ctx context.Context, tenantID string, sizeMB int64, traceID string) error
	CheckVolumeResizeQuota(ctx context.Context, tenantID string, deltaMB int64, traceID string) error
	CheckNetworkQuota(ctx context.Context, tenantID string, traceID string) error
	LockTenant(tenantID string) func()
}

// Deps supplies shared control-plane dependencies to all domain handlers.
type Deps struct {
	Store         *store.Store
	Scheduler     *scheduler.Scheduler
	Hub           *nodelink.Hub
	Artifacts     *artifact.Service
	Metrics       *telemetry.ComputeMetrics
	Logger        *slog.Logger
	Auth          AuthService
	Quotas        QuotaChecker
	LoginLimiter  LoginRateLimiter
	AllowedOrigin string
	DownloadsDir  string
	InstallScript []byte
}

// TraceID extracts the correlation request ID from r.
func TraceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	if id := telemetry.CorrelationFromContext(r.Context()).RequestID; id != "" {
		return id
	}
	return r.Header.Get("X-Request-ID")
}

// WriteJSON encodes payload as JSON with the given HTTP status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError writes a structured api.APIError response, mapping store sentinel errors.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	traceID := TraceID(r)
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		if apiErr.TraceID == "" {
			apiErr.TraceID = traceID
		}
		WriteJSON(w, apiErr.HTTPStatus(), apiErr)
		return
	}

	switch {
	case errors.Is(err, store.ErrNotFound):
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "resource not found", traceID))
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrAlreadyExists):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	case errors.Is(err, scheduler.ErrInsufficientCapacity):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	case errors.Is(err, scheduler.ErrSandboxNotBound), errors.Is(err, scheduler.ErrNodeNotReady):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	case errors.Is(err, scheduler.ErrResourceDeleting):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	default:
		WriteJSON(w, http.StatusInternalServerError, api.NewAPIError(api.ErrCodeInternalError, "internal server error", traceID))
	}
}

const maxJSONBodyBytes int64 = 1 << 20 // 1 MiB

// DecodeJSON decodes the JSON request body into dst, enforcing a 1 MiB body limit
// and rejecting empty or malformed input.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "empty request body", TraceID(r)))
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			WriteJSON(w, http.StatusRequestEntityTooLarge, api.NewAPIError(api.ErrCodeBadRequest, "request body too large", TraceID(r)))
			return false
		}
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "invalid json: "+err.Error(), TraceID(r)))
		return false
	}
	return true
}

// wsOriginPatterns builds safe WebSocket OriginPatterns from Deps.AllowedOrigin.
// When AllowedOrigin is empty, coder/websocket enforces same-origin (matching r.Host)
// for browser requests while allowing non-browser clients that omit Origin.
func (d *Deps) wsOriginPatterns() []string {
	allowed := strings.TrimSpace(d.AllowedOrigin)
	if allowed == "" {
		return nil
	}
	if allowed == "*" {
		return []string{"*"}
	}
	var patterns []string
	for _, cand := range strings.Split(allowed, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if u, err := url.Parse(cand); err == nil && u.Host != "" {
			patterns = append(patterns, u.Host)
		} else {
			patterns = append(patterns, cand)
		}
	}
	return patterns
}

// lockTenantQuota acquires the per-tenant quota mutex if a QuotaChecker is configured.
func (d *Deps) lockTenantQuota(tenantID string) func() {
	if d.Quotas == nil {
		return func() {}
	}
	return d.Quotas.LockTenant(tenantID)
}

// effectiveResourceVector mirrors apiserver.EffectiveResourceVector for handler quota calls.
func effectiveResourceVector(res model.ResourceRequirements) model.ResourceVector {
	maxI64 := func(a, b int64) int64 {
		if b > a {
			return b
		}
		return a
	}
	return model.ResourceVector{
		MilliVCPU: maxI64(res.Requests.MilliVCPU, res.Limits.MilliVCPU),
		MemoryMB:  maxI64(res.Requests.MemoryMB, res.Limits.MemoryMB),
		DiskMB:    maxI64(res.Requests.DiskMB, res.Limits.DiskMB),
		IOPS:      maxI64(res.Requests.IOPS, res.Limits.IOPS),
		NetMbps:   maxI64(res.Requests.NetMbps, res.Limits.NetMbps),
		GPUs:      maxI64(res.Requests.GPUs, res.Limits.GPUs),
	}
}

// PrincipalFrom returns the authenticated Principal from r's context.
func (d *Deps) PrincipalFrom(r *http.Request) *Principal {
	if d.Auth == nil {
		return nil
	}
	return d.Auth.PrincipalFrom(r.Context())
}

// ListFilterFor builds a tenant-scoped store.ListFilter for non-admins.
func (d *Deps) ListFilterFor(r *http.Request) store.ListFilter {
	p := d.PrincipalFrom(r)
	var f store.ListFilter
	if p != nil && !p.IsAdmin() {
		f.TenantID = p.TenantID
	}
	if q := r.URL.Query().Get("node_id"); q != "" {
		f.NodeID = q
	}
	if q := r.URL.Query().Get("phase"); q != "" {
		f.Phase = q
	}
	return f
}

// RequireTenantAccess checks that the caller may access tenantID.
func (d *Deps) RequireTenantAccess(w http.ResponseWriter, r *http.Request, tenantID string) bool {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return false
	}
	if p.IsAdmin() || (tenantID != "" && p.TenantID == tenantID) {
		return true
	}
	WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "access denied for tenant", TraceID(r)))
	return false
}

// RequireAdmin checks that the caller has the admin role.
func (d *Deps) RequireAdmin(w http.ResponseWriter, r *http.Request) bool {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return false
	}
	if !p.IsAdmin() {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required", TraceID(r)))
		return false
	}
	return true
}

// RecordAudit writes a best-effort AuditEvent to Store.
func (d *Deps) RecordAudit(r *http.Request, action string, kind model.ObjectKind, resourceID, result string, details map[string]any) {
	if d.Store == nil {
		return
	}
	p := d.PrincipalFrom(r)
	tenantID := "tnt_default"
	actorID := "system"
	if p != nil {
		if p.TenantID != "" {
			tenantID = p.TenantID
		}
		if p.UserID != "" {
			actorID = p.UserID
		}
	}
	_ = d.Store.AppendAuditEvent(r.Context(), &model.AuditEvent{
		ID:           store.NewAuditID(),
		TenantID:     tenantID,
		ActorID:      actorID,
		Action:       action,
		ResourceKind: kind,
		ResourceID:   resourceID,
		Result:       result,
		Details:      details,
		RemoteAddr:   r.RemoteAddr,
		CreatedAt:    time.Now().UTC(),
	})
}

// RequestDelete marks an object for deletion by setting DeletionTime (or deleting immediately
// if it has no finalizers).
func (d *Deps) RequestDelete(ctx context.Context, kind model.ObjectKind, id string, meta *model.ObjectMeta) (deleted bool, rv int64, err error) {
	if meta != nil && len(meta.Finalizers) > 0 {
		now := time.Now().UTC()
		rv, err = d.Store.UpdateMeta(ctx, kind, id, meta.ResourceVersion, func(m *model.ObjectMeta) error {
			if m.DeletionTime == nil {
				m.DeletionTime = &now
			}
			return nil
		})
		return false, rv, err
	}
	rv, err = d.Store.Delete(ctx, kind, id)
	return true, rv, err
}
