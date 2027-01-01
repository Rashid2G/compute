package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	headerRequestID = "X-Request-ID"
	headerTenantID  = "X-Compute-Tenant"
)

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
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "resource not found", traceID))
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrAlreadyExists):
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, err.Error(), traceID))
	default:
		WriteJSON(w, http.StatusInternalServerError, api.NewAPIError(api.ErrCodeInternalError, "internal server error", traceID))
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
	case strings.HasPrefix(path, "/api/v1/nodelink"):
		return "/api/v1/nodelink"
	default:
		return "unmatched"
	}
}

// panicRecoveryMiddleware catches unexpected handler panics and emits a structured 500 JSON error.
func panicRecoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				traceID := telemetry.CorrelationFromContext(r.Context()).RequestID
				logger.Error("http handler panic recovered",
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("request_id", traceID),
					slog.Any("panic", rec),
				)
				WriteJSON(w, http.StatusInternalServerError, api.NewAPIError(api.ErrCodeInternalError, "internal server error", traceID))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware sets baseline security headers and explicit CORS allowlist handling.
// When allowedOrigin is empty, arbitrary Origin headers are NOT reflected.
func securityHeadersMiddleware(allowedOrigin string, next http.Handler) http.Handler {
	allowedOrigin = strings.TrimSpace(allowedOrigin)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		reqOrigin := strings.TrimSpace(r.Header.Get("Origin"))
		matchedOrigin := ""
		if allowedOrigin == "*" {
			matchedOrigin = "*"
		} else if allowedOrigin != "" && reqOrigin != "" {
			for _, cand := range strings.Split(allowedOrigin, ",") {
				if strings.TrimSpace(cand) == reqOrigin {
					matchedOrigin = reqOrigin
					break
				}
			}
		}
		if matchedOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", matchedOrigin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, X-API-Key, Content-Type, X-Request-ID, X-Compute-Tenant")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			if reqOrigin != "" && matchedOrigin == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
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
	if len(l.buckets) > 1000 {
		for k, tb := range l.buckets {
			if now.Sub(tb.lastTime) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
	}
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

// LoginRateLimiter bounds brute-force login attempts per remote IP and per username.
type LoginRateLimiter struct {
	ipLimiter   *TenantRateLimiter
	userLimiter *TenantRateLimiter
}

// NewLoginRateLimiter constructs a LoginRateLimiter with sensible per-IP and per-account budgets.
func NewLoginRateLimiter(ipRPS float64, ipBurst int, userRPS float64, userBurst int) *LoginRateLimiter {
	if ipRPS <= 0 {
		ipRPS = 1.0 // 60/min steady
	}
	if ipBurst <= 0 {
		ipBurst = 15
	}
	if userRPS <= 0 {
		userRPS = 0.5 // 30/min steady
	}
	if userBurst <= 0 {
		userBurst = 10
	}
	return &LoginRateLimiter{
		ipLimiter:   NewTenantRateLimiter(ipRPS, ipBurst),
		userLimiter: NewTenantRateLimiter(userRPS, userBurst),
	}
}

// AllowLogin checks both per-IP and per-username rate limits for a login attempt.
func (l *LoginRateLimiter) AllowLogin(remoteAddr, username string) bool {
	if l == nil {
		return true
	}
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		host = "unknown"
	}
	if !l.ipLimiter.Allow("ip:" + host) {
		return false
	}
	userKey := strings.ToLower(strings.TrimSpace(username))
	if userKey != "" {
		if !l.userLimiter.Allow("user:" + userKey) {
			return false
		}
	}
	return true
}

// --- Quota Admission Checkers & Per-Tenant Serialization ---

type tenantQuotaLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newTenantQuotaLocks() *tenantQuotaLocks {
	return &tenantQuotaLocks{locks: make(map[string]*sync.Mutex)}
}

func (t *tenantQuotaLocks) lock(tenantID string) func() {
	if tenantID == "" {
		tenantID = DefaultTenantID
	}
	t.mu.Lock()
	m, ok := t.locks[tenantID]
	if !ok {
		m = &sync.Mutex{}
		t.locks[tenantID] = m
	}
	t.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// EffectiveResourceVector computes the effective admission vector for quota checks,
// using max(Requests, Limits) per component so zero-request / high-limit specs cannot bypass quotas.
func EffectiveResourceVector(res model.ResourceRequirements) model.ResourceVector {
	maxInt64 := func(a, b int64) int64 {
		if b > a {
			return b
		}
		return a
	}
	return model.ResourceVector{
		MilliVCPU: maxInt64(res.Requests.MilliVCPU, res.Limits.MilliVCPU),
		MemoryMB:  maxInt64(res.Requests.MemoryMB, res.Limits.MemoryMB),
		DiskMB:    maxInt64(res.Requests.DiskMB, res.Limits.DiskMB),
		IOPS:      maxInt64(res.Requests.IOPS, res.Limits.IOPS),
		NetMbps:   maxInt64(res.Requests.NetMbps, res.Limits.NetMbps),
		GPUs:      maxInt64(res.Requests.GPUs, res.Limits.GPUs),
	}
}

func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func saturatingAddVec(a, b model.ResourceVector) model.ResourceVector {
	return model.ResourceVector{
		MilliVCPU: saturatingAdd(a.MilliVCPU, b.MilliVCPU),
		MemoryMB:  saturatingAdd(a.MemoryMB, b.MemoryMB),
		DiskMB:    saturatingAdd(a.DiskMB, b.DiskMB),
		IOPS:      saturatingAdd(a.IOPS, b.IOPS),
		NetMbps:   saturatingAdd(a.NetMbps, b.NetMbps),
		GPUs:      saturatingAdd(a.GPUs, b.GPUs),
	}
}

func exceedsQuota(used, req, limit int64) bool {
	if limit <= 0 {
		return false
	}
	if req < 0 {
		return true
	}
	if used >= limit {
		return req > 0
	}
	return req > limit-used
}

func tenantDiskUsage(ctx context.Context, st *store.Store, tenantID string, sandboxes []model.Sandbox, pendingJobs []model.Job) (int64, error) {
	var usedDisk int64
	for i := range sandboxes {
		usedDisk = saturatingAdd(usedDisk, EffectiveResourceVector(sandboxes[i].Spec.Resources).DiskMB)
	}
	for i := range pendingJobs {
		usedDisk = saturatingAdd(usedDisk, EffectiveResourceVector(pendingJobs[i].Spec.Template.Resources).DiskMB)
	}
	volumes, _, err := store.ListTyped[model.Volume](ctx, st, model.KindVolume, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return 0, err
	}
	for i := range volumes {
		if volumes[i].Spec.SizeMB > 0 {
			usedDisk = saturatingAdd(usedDisk, volumes[i].Spec.SizeMB)
		}
	}
	return usedDisk, nil
}

func listPendingUnspawnedJobs(ctx context.Context, st *store.Store, tenantID string) ([]model.Job, error) {
	jobs, _, err := store.ListTyped[model.Job](ctx, st, model.KindJob, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return nil, err
	}
	var out []model.Job
	for i := range jobs {
		j := &jobs[i]
		if j.IsDeleting() {
			continue
		}
		if j.Status.ActiveSandboxID != "" {
			// Already represented by its active sandbox.
			continue
		}
		if j.Status.Phase == "" || j.Status.Phase == "Pending" || j.Status.Phase == "Running" || j.Status.Phase == "Active" {
			out = append(out, *j)
		}
	}
	return out, nil
}

// CheckSandboxQuota verifies that creating a sandbox (or job) with req fits within the tenant's quota.
// Fails closed when the tenant record does not exist, rejects negative values, uses overflow-safe
// comparisons, unifies DiskMB across sandboxes and volumes, and counts pending jobs.
func CheckSandboxQuota(ctx context.Context, st *store.Store, tenantID string, req model.ResourceVector, traceID string) error {
	if req.HasNegative() {
		return api.NewAPIError(api.ErrCodeBadRequest, "resource requests/limits must be non-negative", traceID)
	}
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.NewAPIError(api.ErrCodePermissionDenied, "tenant not found", traceID)
		}
		return err
	}

	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, st, model.KindSandbox, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	pendingJobs, err := listPendingUnspawnedJobs(ctx, st, tenantID)
	if err != nil {
		return err
	}
	totalCount := len(sandboxes) + len(pendingJobs)
	if tenant.Spec.MaxSandboxes > 0 && totalCount >= tenant.Spec.MaxSandboxes {
		return api.NewQuotaError("max_sandboxes", int64(tenant.Spec.MaxSandboxes), int64(totalCount), 1, traceID)
	}

	quota := tenant.Spec.Quota
	if quota.IsZero() {
		return nil
	}
	var used model.ResourceVector
	for i := range sandboxes {
		used = saturatingAddVec(used, EffectiveResourceVector(sandboxes[i].Spec.Resources))
	}
	for i := range pendingJobs {
		used = saturatingAddVec(used, EffectiveResourceVector(pendingJobs[i].Spec.Template.Resources))
	}
	if exceedsQuota(used.MilliVCPU, req.MilliVCPU, quota.MilliVCPU) {
		return api.NewQuotaError("milli_vcpu", quota.MilliVCPU, used.MilliVCPU, req.MilliVCPU, traceID)
	}
	if exceedsQuota(used.MemoryMB, req.MemoryMB, quota.MemoryMB) {
		return api.NewQuotaError("memory_mb", quota.MemoryMB, used.MemoryMB, req.MemoryMB, traceID)
	}
	if quota.DiskMB > 0 {
		usedDisk, err := tenantDiskUsage(ctx, st, tenantID, sandboxes, pendingJobs)
		if err != nil {
			return err
		}
		if exceedsQuota(usedDisk, req.DiskMB, quota.DiskMB) {
			return api.NewQuotaError("disk_mb", quota.DiskMB, usedDisk, req.DiskMB, traceID)
		}
	}
	if exceedsQuota(used.GPUs, req.GPUs, quota.GPUs) {
		return api.NewQuotaError("gpus", quota.GPUs, used.GPUs, req.GPUs, traceID)
	}
	return nil
}

// CheckSandboxUpdateQuota validates a sandbox spec update (PATCH) against tenant resource quotas
// without checking MaxSandboxes count (since the sandbox already exists).
func CheckSandboxUpdateQuota(ctx context.Context, st *store.Store, tenantID, sandboxID string, newReq model.ResourceVector, traceID string) error {
	if newReq.HasNegative() {
		return api.NewAPIError(api.ErrCodeBadRequest, "resource requests/limits must be non-negative", traceID)
	}
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.NewAPIError(api.ErrCodePermissionDenied, "tenant not found", traceID)
		}
		return err
	}
	quota := tenant.Spec.Quota
	if quota.IsZero() {
		return nil
	}
	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, st, model.KindSandbox, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	pendingJobs, err := listPendingUnspawnedJobs(ctx, st, tenantID)
	if err != nil {
		return err
	}
	var used model.ResourceVector
	otherSandboxes := make([]model.Sandbox, 0, len(sandboxes))
	for i := range sandboxes {
		if sandboxes[i].ID == sandboxID {
			continue
		}
		otherSandboxes = append(otherSandboxes, sandboxes[i])
		used = saturatingAddVec(used, EffectiveResourceVector(sandboxes[i].Spec.Resources))
	}
	for i := range pendingJobs {
		used = saturatingAddVec(used, EffectiveResourceVector(pendingJobs[i].Spec.Template.Resources))
	}
	if exceedsQuota(used.MilliVCPU, newReq.MilliVCPU, quota.MilliVCPU) {
		return api.NewQuotaError("milli_vcpu", quota.MilliVCPU, used.MilliVCPU, newReq.MilliVCPU, traceID)
	}
	if exceedsQuota(used.MemoryMB, newReq.MemoryMB, quota.MemoryMB) {
		return api.NewQuotaError("memory_mb", quota.MemoryMB, used.MemoryMB, newReq.MemoryMB, traceID)
	}
	if quota.DiskMB > 0 {
		usedDisk, err := tenantDiskUsage(ctx, st, tenantID, otherSandboxes, pendingJobs)
		if err != nil {
			return err
		}
		if exceedsQuota(usedDisk, newReq.DiskMB, quota.DiskMB) {
			return api.NewQuotaError("disk_mb", quota.DiskMB, usedDisk, newReq.DiskMB, traceID)
		}
	}
	if exceedsQuota(used.GPUs, newReq.GPUs, quota.GPUs) {
		return api.NewQuotaError("gpus", quota.GPUs, used.GPUs, newReq.GPUs, traceID)
	}
	return nil
}

// CheckVolumeQuota verifies that creating a volume of sizeMB fits within the tenant's quota.
func CheckVolumeQuota(ctx context.Context, st *store.Store, tenantID string, sizeMB int64, traceID string) error {
	if sizeMB <= 0 {
		return api.NewAPIError(api.ErrCodeBadRequest, "volume size_mb must be positive", traceID)
	}
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.NewAPIError(api.ErrCodePermissionDenied, "tenant not found", traceID)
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
	return checkUnifiedDiskQuota(ctx, st, tenantID, tenant.Spec.Quota.DiskMB, sizeMB, traceID)
}

// CheckVolumeResizeQuota verifies that growing an existing volume by deltaMB fits within
// the tenant's unified DiskMB quota without failing on MaxVolumes count.
func CheckVolumeResizeQuota(ctx context.Context, st *store.Store, tenantID string, deltaMB int64, traceID string) error {
	if deltaMB <= 0 {
		return api.NewAPIError(api.ErrCodeBadRequest, "resize delta must be positive", traceID)
	}
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.NewAPIError(api.ErrCodePermissionDenied, "tenant not found", traceID)
		}
		return err
	}
	return checkUnifiedDiskQuota(ctx, st, tenantID, tenant.Spec.Quota.DiskMB, deltaMB, traceID)
}

func checkUnifiedDiskQuota(ctx context.Context, st *store.Store, tenantID string, diskLimit, reqMB int64, traceID string) error {
	if diskLimit <= 0 {
		return nil
	}
	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, st, model.KindSandbox, store.ListFilter{TenantID: tenantID})
	if err != nil {
		return err
	}
	pendingJobs, err := listPendingUnspawnedJobs(ctx, st, tenantID)
	if err != nil {
		return err
	}
	usedDisk, err := tenantDiskUsage(ctx, st, tenantID, sandboxes, pendingJobs)
	if err != nil {
		return err
	}
	if exceedsQuota(usedDisk, reqMB, diskLimit) {
		return api.NewQuotaError("disk_mb", diskLimit, usedDisk, reqMB, traceID)
	}
	return nil
}

// CheckNetworkQuota verifies that creating a network fits within the tenant's MaxNetworks quota.
func CheckNetworkQuota(ctx context.Context, st *store.Store, tenantID string, traceID string) error {
	var tenant model.Tenant
	if err := st.Get(ctx, model.KindTenant, tenantID, &tenant); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return api.NewAPIError(api.ErrCodePermissionDenied, "tenant not found", traceID)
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

func isWebSocketUpgradePath(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return true
	}
	p := r.URL.Path
	return p == "/api/v1/watch" || strings.HasSuffix(p, "/console")
}

// extractBearerToken extracts a Bearer token from Authorization header, X-API-Key header,
// or query param "token" (strictly restricted to WebSocket upgrade paths).
func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey
	}
	if isWebSocketUpgradePath(r) {
		if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
			return tok
		}
	}
	return ""
}

// applyTenantHeader enforces safe X-Compute-Tenant handling:
//   - Admins may impersonate an existing tenant via X-Compute-Tenant.
//   - Non-admins supplying a different tenant ID are rejected with 403 Forbidden.
func applyTenantHeader(ctx context.Context, st *store.Store, r *http.Request, p *Principal, traceID string) *api.APIError {
	hdrTenant := strings.TrimSpace(r.Header.Get(headerTenantID))
	if hdrTenant == "" {
		return nil
	}
	if !p.IsAdmin() {
		if hdrTenant != p.TenantID {
			return api.NewAPIError(api.ErrCodePermissionDenied, "non-admin cannot override tenant via X-Compute-Tenant", traceID)
		}
		return nil
	}
	if st != nil {
		var t model.Tenant
		if err := st.Get(ctx, model.KindTenant, hdrTenant, &t); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return api.NewAPIError(api.ErrCodeNotFound, "requested X-Compute-Tenant not found", traceID)
			}
			return api.NewAPIError(api.ErrCodeInternalError, "failed to validate tenant header", traceID)
		}
	}
	p.TenantID = hdrTenant
	return nil
}

// wrapAuth applies authentication, RBAC write/scope checks, X-Compute-Tenant enforcement,
// correlation tenant enrichment, and per-tenant APF rate limiting.
func wrapAuth(auth *Authenticator, limiter *TenantRateLimiter, requireWrite bool, requiredScope string, handler http.HandlerFunc) http.Handler {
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
		if apiErr := applyTenantHeader(r.Context(), auth.store, r, principal, traceID); apiErr != nil {
			WriteJSON(w, apiErr.HTTPStatus(), apiErr)
			return
		}
		if requireWrite && !principal.CanWrite() {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "write permission required", traceID))
			return
		}
		if requiredScope != "" && !principal.HasScope(requiredScope) {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "insufficient api key scope: "+requiredScope, traceID))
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

// wrapArtifactBlobAuth protects /api/v1/artifacts/blobs/ endpoints with user auth (JWT/API key)
// plus worker node-token auth for GET/HEAD chunk and manifest reads.
func wrapArtifactBlobAuth(auth *Authenticator, limiter *TenantRateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID := telemetry.CorrelationFromContext(r.Context()).RequestID
		rawTok := extractBearerToken(r)
		if rawTok == "" {
			WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "missing bearer token", traceID))
			return
		}

		isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

		// Worker node-token authentication is allowed exclusively for read operations (GET/HEAD).
		if IsNodeToken(rawTok) {
			if !isRead {
				WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "node tokens are read-only for artifact blobs", traceID))
				return
			}
			if _, err := auth.AuthenticateNodeToken(r.Context(), rawTok); err != nil {
				WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, fmt.Sprintf("node token authentication failed: %v", err), traceID))
				return
			}
			ctx := artifact.WithCaller(r.Context(), &artifact.Caller{
				IsNodeToken: true,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		principal, err := auth.AuthenticateToken(r.Context(), rawTok)
		if err != nil {
			WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, fmt.Sprintf("authentication failed: %v", err), traceID))
			return
		}
		if apiErr := applyTenantHeader(r.Context(), auth.store, r, principal, traceID); apiErr != nil {
			WriteJSON(w, apiErr.HTTPStatus(), apiErr)
			return
		}

		requiredScope := "artifacts:read"
		if !isRead {
			requiredScope = "artifacts:write"
			if !principal.CanWrite() {
				WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "write permission required", traceID))
				return
			}
		}
		if !principal.HasScope(requiredScope) {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "insufficient api key scope: "+requiredScope, traceID))
			return
		}
		if !limiter.Allow(principal.TenantID) {
			WriteJSON(w, http.StatusTooManyRequests, api.NewAPIError(api.ErrCodeRateLimited, "tenant rate limit exceeded", traceID))
			return
		}

		ctx := WithPrincipal(r.Context(), principal)
		ctx = telemetry.WithCorrelation(ctx, telemetry.Correlation{TenantID: principal.TenantID})
		ctx = artifact.WithCaller(ctx, &artifact.Caller{
			UserID:   principal.UserID,
			TenantID: principal.TenantID,
			IsAdmin:  principal.IsAdmin(),
			CanWrite: principal.CanWrite(),
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
