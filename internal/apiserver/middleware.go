package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

const headerRequestID = "X-Request-ID"

// WriteJSON encodes payload as JSON with the given HTTP status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError writes a structured api.APIError response, mapping store sentinel errors
// (ErrNotFound -> 404, ErrConflict -> 409, ErrAlreadyExists -> 409) automatically.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	traceID := ""
	if r != nil {
		traceID = telemetry.CorrelationFromContext(r.Context()).RequestID
		if traceID == "" {
			traceID = r.Header.Get(headerRequestID)
		}
	}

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
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, err.Error(), traceID))
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrAlreadyExists):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	default:
		WriteJSON(w, http.StatusInternalServerError, api.NewAPIError(api.ErrCodeInternalError, err.Error(), traceID))
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap allows http.ResponseController and WebSocket hijacking to reach the underlying writer.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// correlationMiddleware assigns or propagates X-Request-ID, injects telemetry.Correlation
// into the request context, and logs a structured slog summary after each request.
func correlationMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get(headerRequestID))
		if reqID == "" {
			reqID = "req_" + uuid.NewString()
		}
		w.Header().Set(headerRequestID, reqID)

		ctx := telemetry.WithCorrelation(r.Context(), telemetry.Correlation{
			RequestID: reqID,
		})
		r = r.WithContext(ctx)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r)
		dur := time.Since(start)

		reqLogger := telemetry.LoggerFromContext(r.Context(), logger)
		reqLogger.Info("http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("duration", dur),
		)
	})
}

// metricsMiddleware records compute_http_requests_total and compute_http_request_duration_seconds.
func metricsMiddleware(metrics *telemetry.ComputeMetrics, next http.Handler) http.Handler {
	if metrics == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r)
		dur := time.Since(start).Seconds()

		route := r.Pattern
		if route == "" {
			route = normalizeRouteLabel(r.URL.Path)
		}
		if metrics.HTTPRequestsTotal != nil {
			metrics.HTTPRequestsTotal.Inc(r.Method, route, strconv.Itoa(rec.status))
		}
		if metrics.HTTPRequestDurationSeconds != nil {
			metrics.HTTPRequestDurationSeconds.Observe(dur, r.Method, route)
		}
	})
}

func normalizeRouteLabel(path string) string {
	switch {
	case strings.HasPrefix(path, "/api/v1/artifacts/blobs/"):
		return "/api/v1/artifacts/blobs/*"
	case strings.HasPrefix(path, "/api/v1/"):
		return path
	default:
		return path
	}
}

// securityHeadersMiddleware sets baseline security headers and permissive CORS for API calls.
func securityHeadersMiddleware(allowedOrigin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		origin := allowedOrigin
		if origin == "" {
			origin = r.Header.Get("Origin")
		}
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, X-API-Key, Content-Type, X-Request-ID")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- Per-Tenant APF (API Priority & Fairness) Token-Bucket Rate Limiter ---

type tokenBucket struct {
	tokens   float64
	lastTime time.Time
}

// TenantRateLimiter enforces a configurable token-bucket rate limit per tenant ID
// so one noisy tenant cannot exhaust API server capacity.
type TenantRateLimiter struct {
	mu      sync.Mutex
	rps     float64
	burst   float64
	buckets map[string]*tokenBucket
	nowFn   func() time.Time
}

// NewTenantRateLimiter creates a per-tenant token-bucket limiter.
// If rps <= 0, rate limiting is disabled (Allow always returns true).
func NewTenantRateLimiter(rps float64, burst int) *TenantRateLimiter {
	if burst <= 0 && rps > 0 {
		burst = int(rps)
		if burst < 1 {
			burst = 1
		}
	}
	return &TenantRateLimiter{
		rps:     rps,
		burst:   float64(burst),
		buckets: make(map[string]*tokenBucket),
		nowFn:   time.Now,
	}
}

// Allow reports whether tenantID may proceed with one request right now.
func (l *TenantRateLimiter) Allow(tenantID string) bool {
	if l == nil || l.rps <= 0 {
		return true
	}
	if tenantID == "" {
		tenantID = DefaultTenantID
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFn()
	b, ok := l.buckets[tenantID]
	if !ok {
		l.buckets[tenantID] = &tokenBucket{
			tokens:   l.burst - 1,
			lastTime: now,
		}
		return l.burst >= 1
	}

	elapsed := now.Sub(b.lastTime).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rps
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.lastTime = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// --- Quota Admission Checkers ---

// CheckSandboxQuota verifies that creating a sandbox with req fits within the tenant's quota.
func CheckSandboxQuota(ctx context.Context, st *store.Store, tenantID string, req model.ResourceVector, traceID string) error {
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, st, model.KindSandbox, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	if tenant.Spec.MaxSandboxes > 0 && len(sandboxes) >= tenant.Spec.MaxSandboxes {
		return api.NewQuotaError("max_sandboxes", int64(tenant.Spec.MaxSandboxes), int64(len(sandboxes)), 1, traceID)
	}

	quota := tenant.Spec.Quota
	if quota.IsZero() {
		return nil
	}
	var used model.ResourceVector
	for i := range sandboxes {
		used = used.Add(sandboxes[i].Spec.Resources.Requests)
	}
	if quota.MilliVCPU > 0 && used.MilliVCPU+req.MilliVCPU > quota.MilliVCPU {
		return api.NewQuotaError("milli_vcpu", quota.MilliVCPU, used.MilliVCPU, req.MilliVCPU, traceID)
	}
	if quota.MemoryMB > 0 && used.MemoryMB+req.MemoryMB > quota.MemoryMB {
		return api.NewQuotaError("memory_mb", quota.MemoryMB, used.MemoryMB, req.MemoryMB, traceID)
	}
	if quota.DiskMB > 0 && used.DiskMB+req.DiskMB > quota.DiskMB {
		return api.NewQuotaError("disk_mb", quota.DiskMB, used.DiskMB, req.DiskMB, traceID)
	}
	if quota.GPUs > 0 && used.GPUs+req.GPUs > quota.GPUs {
		return api.NewQuotaError("gpus", quota.GPUs, used.GPUs, req.GPUs, traceID)
	}
	return nil
}

// CheckVolumeQuota verifies that creating a volume of sizeMB fits within the tenant's quota.
func CheckVolumeQuota(ctx context.Context, st *store.Store, tenantID string, sizeMB int64, traceID string) error {
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	volumes, _, err := store.ListTyped[model.Volume](ctx, st, model.KindVolume, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	if tenant.Spec.MaxVolumes > 0 && len(volumes) >= tenant.Spec.MaxVolumes {
		return api.NewQuotaError("max_volumes", int64(tenant.Spec.MaxVolumes), int64(len(volumes)), 1, traceID)
	}
	if tenant.Spec.Quota.DiskMB > 0 {
		var usedDisk int64
		for i := range volumes {
			usedDisk += volumes[i].Spec.SizeMB
		}
		if usedDisk+sizeMB > tenant.Spec.Quota.DiskMB {
			return api.NewQuotaError("disk_mb", tenant.Spec.Quota.DiskMB, usedDisk, sizeMB, traceID)
		}
	}
	return nil
}

// CheckNetworkQuota verifies that creating a network fits within the tenant's MaxNetworks quota.
func CheckNetworkQuota(ctx context.Context, st *store.Store, tenantID string, traceID string) error {
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if tenant.Spec.MaxNetworks <= 0 {
		return nil
	}
	networks, _, err := store.ListTyped[model.Network](ctx, st, model.KindNetwork, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	if len(networks) >= tenant.Spec.MaxNetworks {
		return api.NewQuotaError("max_networks", int64(tenant.Spec.MaxNetworks), int64(len(networks)), 1, traceID)
	}
	return nil
}

// extractBearerToken extracts a Bearer token from Authorization header, X-API-Key header, or query param "token" (for WebSockets).
func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey
	}
	if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
		return tok
	}
	return ""
}

// wrapAuth applies authentication, correlation tenant enrichment, and per-tenant APF rate limiting.
func wrapAuth(auth *Authenticator, limiter *TenantRateLimiter, handler http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID := telemetry.CorrelationFromContext(r.Context()).RequestID
		rawTok := extractBearerToken(r)
		if rawTok == "" {
			WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "missing bearer token", traceID))
			return
		}
		principal, err := auth.AuthenticateToken(r.Context(), rawTok)
		if err != nil {
			WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, fmt.Sprintf("authentication failed: %v", err), traceID))
			return
		}
		if !limiter.Allow(principal.TenantID) {
			WriteJSON(w, http.StatusTooManyRequests, api.NewAPIError(api.ErrCodeRateLimited, "tenant rate limit exceeded", traceID))
			return
		}
		ctx := WithPrincipal(r.Context(), principal)
		ctx = telemetry.WithCorrelation(ctx, telemetry.Correlation{TenantID: principal.TenantID})
		handler(w, r.WithContext(ctx))
	})
}
